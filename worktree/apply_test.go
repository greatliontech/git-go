package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestApplyPatchProfilesCheckOnlyIntentToAddAndConversions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-install-index",
		"REQ-patch-apply-install-files",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	headTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"a.txt": {mode: object.ModeRegular, data: []byte("alpha\nbeta\n")},
	})
	headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "init\n")
	refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

	// Filter: Clean strips "$SMUDGED\n" prefix; Smudge prepends "$SMUDGED\n".
	fl := worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		raw, err := io.ReadAll(src)
		if err != nil {
			return nil, err
		}
		switch req.Direction {
		case worktree.FilterClean:
			raw = bytes.TrimPrefix(raw, []byte("$SMUDGED\n"))
		case worktree.FilterSmudge:
			if !bytes.HasPrefix(raw, []byte("$SMUDGED\n")) {
				raw = append([]byte("$SMUDGED\n"), raw...)
			}
		}
		return io.NopCloser(bytes.NewReader(raw)), nil
	})

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, headTree)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	_ = ws.WriteFile(ctx, "a.txt", strings.NewReader("$SMUDGED\nalpha\nbeta\n"), worktree.WriteOptions{})

	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		Filter:  fl,
	})
	if err != nil {
		t.Fatal(err)
	}

	wire := []byte(strings.Join([]string{
		"diff --git a/a.txt b/a.txt",
		"--- a/a.txt",
		"+++ b/a.txt",
		"@@ -1,2 +1,2 @@",
		" alpha",
		"-beta",
		"+BETA",
		"diff --git a/created.txt b/created.txt",
		"new file mode 100644",
		"--- /dev/null",
		"+++ b/created.txt",
		"@@ -0,0 +1 @@",
		"+hello",
		"",
	}, "\n"))

	// 1. CheckOnly mutates neither workspace, index, object store, nor recorder (`REQ-patch-apply-check`).
	objs.mu.RLock()
	beforeObjCount := len(objs.objects)
	objs.mu.RUnlock()
	recorderCalled := false
	chkOpts := worktree.DefaultApplyPatchOptions()
	chkOpts.WirePatch = wire
	chkOpts.Apply.TargetProfile = patch.TargetIndexAndFiles
	chkOpts.Apply.CheckOnly = true
	chkOpts.ConflictRecorder = worktree.ConflictRecorderFuncs{
		RecordConflictsFunc: func(context.Context, worktree.ConflictRecordRequest) (worktree.ConflictRecordResult, error) {
			recorderCalled = true
			return worktree.ConflictRecordResult{}, nil
		},
	}
	if _, err := wt.ApplyPatch(ctx, chkOpts); err != nil {
		t.Fatalf("ApplyPatch(CheckOnly): %v", err)
	}
	objs.mu.RLock()
	afterObjCount := len(objs.objects)
	objs.mu.RUnlock()
	if afterObjCount != beforeObjCount || recorderCalled {
		t.Fatalf("CheckOnly mutated objects (%d -> %d) or called recorder (%v)", beforeObjCount, afterObjCount, recorderCalled)
	}
	if _, err := ws.Lstat(ctx, "created.txt"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatalf("CheckOnly created workspace file: %v", err)
	}

	// 2. TargetFiles + IntentToAdd writes smudged files and adds created.txt as IntentToAdd while leaving a.txt index entry at old ID (`REQ-patch-apply-intent`, `REQ-patch-apply-conversions`).
	filesOpts := worktree.DefaultApplyPatchOptions()
	filesOpts.WirePatch = wire
	filesOpts.Apply.TargetProfile = patch.TargetFiles
	filesOpts.Apply.IntentToAdd = true
	filesRes, err := wt.ApplyPatch(ctx, filesOpts)
	if err != nil {
		t.Fatalf("ApplyPatch(TargetFiles+IntentToAdd): %v", err)
	}
	if !filesRes.FileInstall.IndexUpdated {
		t.Fatalf("expected IndexUpdated for IntentToAdd, got %+v", filesRes.FileInstall)
	}
	aWS, _ := ws.ReadFile(ctx, "a.txt")
	cWS, _ := ws.ReadFile(ctx, "created.txt")
	if string(aWS) != "$SMUDGED\nalpha\nBETA\n" || string(cWS) != "$SMUDGED\nhello\n" {
		t.Fatalf("unexpected smudged workspace files: a=%q created=%q", aWS, cWS)
	}
	curIdx, _ := wt.Index(ctx)
	cEnt, ok := curIdx.Entry("created.txt")
	if !ok || !cEnt.Flags.IntentToAdd || cEnt.ID != object.SHA1.EmptyBlobID() {
		t.Fatalf("expected IntentToAdd entry for created.txt, got %+v (ok=%v)", cEnt, ok)
	}
	origA, _ := headTree.Entry(ctx, "a.txt")
	aEnt, _ := curIdx.Entry("a.txt")
	if aEnt.ID != origA.TargetID() {
		t.Fatalf("TargetFiles unexpectedly updated tracked index entry a.txt: %s != %s", aEnt.ID, origA.TargetID())
	}

	// 3. TargetIndexAndFiles refuses when workspace a.txt diverges from index a.txt!
	bothOpts := worktree.DefaultApplyPatchOptions()
	bothOpts.WirePatch = []byte(strings.Join([]string{
		"diff --git a/a.txt b/a.txt",
		"--- a/a.txt",
		"+++ b/a.txt",
		"@@ -1,2 +1,2 @@",
		" alpha",
		"-beta",
		"+GAMMA",
		"",
	}, "\n"))
	bothOpts.Apply.TargetProfile = patch.TargetIndexAndFiles
	if _, err := wt.ApplyPatch(ctx, bothOpts); !errors.Is(err, patch.ErrPatchNotApplicable) {
		t.Fatalf("expected ErrPatchNotApplicable when workspace diverges from index, got %v", err)
	}

	// 4. TargetCached applies directly to the index despite dirty workspace (`REQ-patch-apply-index-profile`)!
	cachedOpts := bothOpts
	cachedOpts.Apply.TargetProfile = patch.TargetCached
	cachedRes, err := wt.ApplyPatch(ctx, cachedOpts)
	if err != nil {
		t.Fatalf("ApplyPatch(TargetCached): %v", err)
	}
	if !slices.Equal(cachedRes.IndexInstall.Mutations.Updated, []string{"a.txt"}) {
		t.Fatalf("unexpected TargetCached mutations: %+v", cachedRes.IndexInstall)
	}
	// Workspace still has BETA!
	aWSAfter, _ := ws.ReadFile(ctx, "a.txt")
	if string(aWSAfter) != "$SMUDGED\nalpha\nBETA\n" {
		t.Fatalf("TargetCached touched workspace: %q", aWSAfter)
	}
}

func TestInstallPatchBareFilesStaleIndexAndThreeWayRerere(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-install-bare-files",
		"REQ-patch-apply-rerere-input",
		"REQ-patch-apply-rerere",
		"REQ-patch-mail-tier-boundary",
	)

	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	// 1. Bare workspace ObservePatchFiles + InstallPatchBareFiles staleness check (`REQ-patch-apply-install-bare-files`, `REQ-patch-apply-install-stale`).
	bareWS, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	_ = bareWS.WriteFile(ctx, "bare.txt", strings.NewReader("one\n"), worktree.WriteOptions{})
	wireBare := []byte("diff --git a/bare.txt b/bare.txt\n--- a/bare.txt\n+++ b/bare.txt\n@@ -1 +1 @@\n-one\n+two\n")
	bareApply := patch.DefaultApplyOptions()
	bareApply.Format = object.SHA1
	repBare, err := patch.ApplyWire(ctx, worktree.NewWorkspaceTargetSource(bareWS), objs, wireBare, bareApply)
	if err != nil {
		t.Fatalf("ApplyWire(bare): %v", err)
	}
	bound, err := worktree.ObservePatchFiles(ctx, bareWS, nil, "bare.txt")
	if err != nil {
		t.Fatalf("ObservePatchFiles: %v", err)
	}
	// Mutate bare.txt after observation -> ErrStalePlan!
	_ = bareWS.WriteFile(ctx, "bare.txt", strings.NewReader("concurrent\n"), worktree.WriteOptions{})
	if _, err := worktree.InstallPatchBareFiles(ctx, bareWS, repBare, worktree.BarePatchInstallOptions{Bound: bound}); !errors.Is(err, worktree.ErrStalePlan) {
		t.Fatalf("expected ErrStalePlan on stale bare file, got %v", err)
	}
	// Restore and install cleanly!
	_ = bareWS.WriteFile(ctx, "bare.txt", strings.NewReader("one\n"), worktree.WriteOptions{})
	bareInst, err := worktree.InstallPatchBareFiles(ctx, bareWS, repBare, worktree.BarePatchInstallOptions{Bound: bound})
	if err != nil || !slices.Equal(bareInst.WrittenPaths, []string{"bare.txt"}) {
		t.Fatalf("InstallPatchBareFiles = (%+v, %v)", bareInst, err)
	}
	if got, _ := bareWS.ReadFile(ctx, "bare.txt"); string(got) != "two\n" {
		t.Fatalf("bare.txt = %q, want %q", got, "two\n")
	}
	// CheckOnly report cannot be installed!
	chkRep := repBare
	chkRep.CheckOnly = true
	if _, err := worktree.InstallPatchBareFiles(ctx, bareWS, chkRep, worktree.BarePatchInstallOptions{}); !errors.Is(err, patch.ErrInvalidApplyOptions) {
		t.Fatalf("expected ErrInvalidApplyOptions on CheckOnly report, got %v", err)
	}

	// 2. InstallPatchIndex reports PersistedIDs even when baseSnap was concurrently replaced (`REQ-patch-apply-install-index`, `REQ-patch-apply-install-stale`).
	baseBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("base-line\n"))
	oursBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ours-line\n"))
	_ = objs.Persist(ctx, baseBlob, oursBlob)

	headTree := persistTestTree(t, ctx, objs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"conf.txt": {mode: object.ModeRegular, data: []byte("ours-line\n")},
	})
	headCommit := persistTestCommit(t, ctx, objs, headTree, nil, "ours\n")
	refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

	idx := index.New(object.SHA1)
	_ = idx.LoadTree(ctx, headTree)
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	ws, _ := worktree.NewTreeWorkspace(object.SHA1, headTree, objs)
	memSt := newMemStateSource(refs)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
		State:   memSt,
	})
	if err != nil {
		t.Fatal(err)
	}

	staleSnap, _ := idxStore.ReadIndex(ctx)
	// Mutate index store behind staleSnap's back!
	_, _ = wt.SetEntries(ctx, []index.Entry{{Path: "extra.txt", Mode: object.ModeRegular, ID: baseBlob.ID(), Stage: index.StageMerged}}, worktree.DirectSetOptions{})
	staleIdxRes, err := wt.InstallPatchIndex(ctx, staleSnap, repBare, 0)
	if !errors.Is(err, index.ErrReplaced) || len(staleIdxRes.PersistedIDs) != 1 {
		t.Fatalf("expected (PersistedIDs len=1, ErrReplaced), got (%+v, %v)", staleIdxRes, err)
	}
	_, _ = wt.RemoveEntries(ctx, []string{"extra.txt"}, 0)

	// 3. Conflicted 3-way ApplyPatch installs conflict markers + stages 1..3 + runs ConflictRecorder + MERGE_RR + AutoUpdateRerere (`REQ-patch-apply-rerere`).
	theirsBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("theirs-line\n"))
	wire3Way := []byte(fmt.Sprintf(strings.Join([]string{
		"diff --git a/conf.txt b/conf.txt",
		"index %s..%s 100644",
		"--- a/conf.txt",
		"+++ b/conf.txt",
		"@@ -1 +1 @@",
		"-base-line",
		"+theirs-line",
		"",
	}, "\n"), baseBlob.ID().String()[:7], theirsBlob.ID().String()[:7]))

	var recordedPaths []string
	twOpts := worktree.DefaultApplyPatchOptions()
	twOpts.WirePatch = wire3Way
	twOpts.Apply.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
	twOpts.AutoUpdateRerere = true
	twOpts.ConflictRecorder = worktree.ConflictRecorderFuncs{
		RecordConflictsFunc: func(_ context.Context, req worktree.ConflictRecordRequest) (worktree.ConflictRecordResult, error) {
			recordedPaths = slices.Clone(req.ConflictedPaths)
			if !req.Index.IsPathConflicted("conf.txt") {
				t.Fatalf("expected conf.txt conflicted in recorder request index")
			}
			markerText, _ := req.Workspace.ReadFile(ctx, "conf.txt")
			if !strings.Contains(string(markerText), "<<<<<<<") {
				t.Fatalf("expected conflict markers in workspace before recorder, got %q", markerText)
			}
			return worktree.ConflictRecordResult{
				HasMergeRR:   true,
				MergeRRBytes: []byte("deadbeef\tconf.txt\x00"),
				AutoUpdated: []worktree.ConflictAutoUpdate{
					{
						Path:    "conf.txt",
						Mode:    object.ModeRegular,
						Content: []byte("rerere-resolved\n"),
					},
				},
			}, nil
		},
	}
	twRes, err := wt.ApplyPatch(ctx, twOpts)
	if err != nil {
		t.Fatalf("ApplyPatch(3way): %v", err)
	}
	if !twRes.Report.HasConflicts() || !slices.Equal(recordedPaths, []string{"conf.txt"}) {
		t.Fatalf("expected 3-way conflict recorded on conf.txt, got report=%+v recorded=%v", twRes.Report, recordedPaths)
	}
	// AutoUpdateRerere resolved conf.txt to stage 0 and wrote MERGE_RR!
	finalIdx, _ := wt.Index(ctx)
	if finalIdx.IsPathConflicted("conf.txt") {
		t.Fatalf("expected AutoUpdateRerere to settle conf.txt in index")
	}
	resolvedWS, _ := ws.ReadFile(ctx, "conf.txt")
	if string(resolvedWS) != "rerere-resolved\n" {
		t.Fatalf("expected AutoUpdateRerere workspace content, got %q", resolvedWS)
	}
	stTree, stCloser, _ := memSt.OpenState()
	defer func() { _ = stCloser.Close() }()
	rrBytes, rErr := stTree.ReadFile(ctx, "MERGE_RR")
	if rErr != nil || string(rrBytes) != "deadbeef\tconf.txt\x00" {
		t.Fatalf("MERGE_RR = (%q, %v), want recorded bytes", rrBytes, rErr)
	}

	// Standalone ObservePatchFiles + InstallPatchBareFiles with non-identity CRLF Filter
	// and atomic *TreeWorkspace rollback on error (`REQ-patch-apply-install-bare-files`, `REQ-patch-apply-conversions`):
	crlfFl := worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		raw, err := io.ReadAll(src)
		if err != nil {
			return nil, err
		}
		if req.Direction == worktree.FilterClean {
			return io.NopCloser(bytes.NewReader(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")))), nil
		}
		lf := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		return io.NopCloser(bytes.NewReader(bytes.ReplaceAll(lf, []byte("\n"), []byte("\r\n")))), nil
	})
	crlfWS, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	_ = crlfWS.WriteFile(ctx, "crlf.txt", strings.NewReader("old\r\n"), worktree.WriteOptions{})
	boundSet, bErr := worktree.ObservePatchFiles(ctx, crlfWS, crlfFl, "crlf.txt")
	if bErr != nil {
		t.Fatalf("ObservePatchFiles(crlfFl): %v", bErr)
	}
	parsedCRLF, pErr := patch.Parse(ctx, []byte("diff --git a/crlf.txt b/crlf.txt\n--- a/crlf.txt\n+++ b/crlf.txt\n@@ -1 +1 @@\n-old\n+new\n"), patch.DefaultParseOptions())
	if pErr != nil {
		t.Fatalf("patch.Parse: %v", pErr)
	}
	bareApplyOpts := patch.DefaultApplyOptions()
	bareApplyOpts.InboundConverter = worktree.FilterInboundConverter(crlfFl)
	bareRep, aErr := patch.Apply(ctx, worktree.NewWorkspaceTargetSource(crlfWS), objs, parsedCRLF, bareApplyOpts)
	if aErr != nil {
		t.Fatalf("patch.Apply(crlfWS): %v", aErr)
	}
	if _, err := worktree.InstallPatchBareFiles(ctx, crlfWS, bareRep, worktree.BarePatchInstallOptions{
		Bound:  boundSet,
		Filter: crlfFl,
	}); err != nil {
		t.Fatalf("InstallPatchBareFiles(crlfFl): %v", err)
	}
	smudgedOut, _ := crlfWS.ReadFile(ctx, "crlf.txt")
	if string(smudgedOut) != "new\r\n" {
		t.Fatalf("InstallPatchBareFiles smudged content = %q, want \"new\\r\\n\"", smudgedOut)
	}

	// Atomic *TreeWorkspace rollback when a later path fails validation/write in InstallPatchBareFiles:
	_ = crlfWS.MkdirAll(ctx, "dirblock")
	multiPatch, mPErr := patch.Parse(ctx, []byte(
		"diff --git a/crlf.txt b/crlf.txt\n--- a/crlf.txt\n+++ b/crlf.txt\n@@ -1 +1 @@\n-new\n+rolledback\n"+
			"diff --git a/dirblock b/dirblock\nnew file mode 100644\n--- /dev/null\n+++ b/dirblock\n@@ -0,0 +1 @@\n+collide\n",
	), patch.DefaultParseOptions())
	if mPErr != nil {
		t.Fatal(mPErr)
	}
	// Apply against a clean view where dirblock is absent so patch.Apply succeeds, then InstallPatchBareFiles hits existing directory dirblock on crlfWS!
	cleanView, _ := worktree.NewTreeWorkspace(object.SHA1, nil, objs)
	_ = cleanView.WriteFile(ctx, "crlf.txt", strings.NewReader("new\n"), worktree.WriteOptions{})
	multiRep, mAErr := patch.Apply(ctx, worktree.NewWorkspaceTargetSource(cleanView), objs, multiPatch, patch.DefaultApplyOptions())
	if mAErr != nil {
		t.Fatal(mAErr)
	}
	if _, err := worktree.InstallPatchBareFiles(ctx, crlfWS, multiRep, worktree.BarePatchInstallOptions{Filter: crlfFl}); err == nil {
		t.Fatal("expected InstallPatchBareFiles to fail when writing over existing directory dirblock")
	}
	stillNew, _ := crlfWS.ReadFile(ctx, "crlf.txt")
	if string(stillNew) != "new\r\n" {
		t.Fatalf("atomic TreeWorkspace leaked partial write on failure: got %q, want \"new\\r\\n\"", stillNew)
	}
}

func TestApplyPatchRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		objs := newMemObjStore(object.SHA1)
		refs := newMemRefStore(object.SHA1)

		oldMap := rapid.MapOfN(
			rapid.StringMatching(`[a-e]{1,3}\.txt`),
			rapid.StringMatching(`([a-z]{1,5}\n){1,4}`),
			1, 4,
		).Draw(rt, "oldMap")
		newMap := rapid.MapOfN(
			rapid.StringMatching(`[a-f]{1,3}\.txt`),
			rapid.StringMatching(`([a-z]{1,5}\n){1,4}`),
			1, 4,
		).Draw(rt, "newMap")
		// Skip identical maps (empty patch is refused by default unless AllowEmpty).
		if len(oldMap) == len(newMap) {
			same := true
			for k, v := range oldMap {
				if newMap[k] != v {
					same = false
					break
				}
			}
			if same {
				return
			}
		}

		oldSpec := make(map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}, len(oldMap))
		for k, v := range oldMap {
			oldSpec[k] = struct {
				mode object.Mode
				data []byte
				id   object.ID
			}{mode: object.ModeRegular, data: []byte(v)}
		}
		newSpec := make(map[string]struct {
			mode object.Mode
			data []byte
			id   object.ID
		}, len(newMap))
		for k, v := range newMap {
			newSpec[k] = struct {
				mode object.Mode
				data []byte
				id   object.ID
			}{mode: object.ModeRegular, data: []byte(v)}
		}
		oldTree := persistTestTree(t, ctx, objs, oldSpec)
		newTree := persistTestTree(t, ctx, objs, newSpec)
		headCommit := persistTestCommit(t, ctx, objs, oldTree, nil, "base\n")
		refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

		changes, err := diff.Trees(ctx, oldTree, newTree, diff.DefaultTreeWalkOptions())
		if err != nil {
			rt.Fatalf("difftree.Trees: %v", err)
		}
		bOpts := patch.DefaultBuildOptions()
		bOpts.Render.Format = object.SHA1
		bOpts.Source = diff.ReaderContentSource(objs)
		builtPatch, err := patch.Build(ctx, changes, bOpts)
		if err != nil {
			rt.Fatalf("patch.Build: %v", err)
		}

		idx := index.New(object.SHA1)
		_ = idx.LoadTree(ctx, oldTree)
		ws, _ := worktree.NewTreeWorkspace(object.SHA1, oldTree, objs)
		wt, err := worktree.Open(objs, refs, ws, newMemIdxStore(object.SHA1, idx, true))
		if err != nil {
			rt.Fatal(err)
		}

		apOpts := worktree.DefaultApplyPatchOptions()
		apOpts.Patch = builtPatch
		apOpts.Apply.TargetProfile = patch.TargetIndexAndFiles
		if _, err := wt.ApplyPatch(ctx, apOpts); err != nil {
			rt.Fatalf("ApplyPatch: %v", err)
		}
		gotTree, err := wt.WriteTree(ctx, 0)
		if err != nil {
			rt.Fatalf("WriteTree: %v", err)
		}
		if gotTree.ID() != newTree.ID() {
			rt.Fatalf("WriteTree after ApplyPatch = %s, want %s", gotTree.ID(), newTree.ID())
		}
		st, err := wt.Status(ctx, worktree.DefaultStatusOptions())
		if err != nil {
			rt.Fatalf("Status: %v", err)
		}
		if len(st.Unstaged) != 0 || len(st.Untracked) != 0 {
			rt.Fatalf("expected clean workspace vs index after TargetIndexAndFiles, got unstaged=%+v untracked=%+v", st.Unstaged, st.Untracked)
		}
	})
}

func TestInstallPatchFilesFilterCloseErrorAndPreWriteIndexValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)
	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, emptyTree); err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{Name: "A", Email: "a@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	headCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("root\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, headCommit); err != nil {
		t.Fatal(err)
	}
	refs.putDirect(reference.MustNewName("HEAD"), headCommit.ID())

	newBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("added\n"))
	_ = objs.Persist(ctx, newBlob)
	newEnt, _ := object.NewEntry("added.txt", object.ModeRegular, newBlob)
	newTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{newEnt})
	_ = objs.Persist(ctx, newTree)

	changes, err := diff.Trees(ctx, emptyTree, newTree, diff.DefaultTreeWalkOptions())
	if err != nil {
		t.Fatal(err)
	}
	bOpts := patch.DefaultBuildOptions()
	bOpts.Render.Format = object.SHA1
	bOpts.Source = diff.ReaderContentSource(objs)
	builtPatch, err := patch.Build(ctx, changes, bOpts)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Non-atomic ApplyPatch when Filter.Convert Close() fails after EOF returns close error and removes newly created file.
	errFilterClose := errors.New("smudge filter close failed")
	innerWS1, _ := worktree.NewTreeWorkspace(object.SHA1, emptyTree, objs)
	nonAtomicWS1 := &nonAtomicTestWS{inner: innerWS1}
	wt1, err := worktree.Open(objs, refs, nonAtomicWS1, newMemIdxStore(object.SHA1, index.New(object.SHA1), true))
	if err != nil {
		t.Fatal(err)
	}
	apOpts1 := worktree.DefaultApplyPatchOptions()
	apOpts1.Patch = builtPatch
	apOpts1.Apply.TargetProfile = patch.TargetIndexAndFiles
	apOpts1.Filter = worktree.FilterFunc(func(_ context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		raw, _ := io.ReadAll(src)
		if req.Direction == worktree.FilterSmudge {
			return &failCloseStream{r: bytes.NewReader(raw), closeErr: errFilterClose}, nil
		}
		return io.NopCloser(bytes.NewReader(raw)), nil
	})
	if _, err := wt1.ApplyPatch(ctx, apOpts1); !errors.Is(err, errFilterClose) || errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("ApplyPatch(Filter Close error) = %v, want %v without ErrStorageFailure", err, errFilterClose)
	}
	if _, lErr := nonAtomicWS1.Lstat(ctx, "added.txt"); !errors.Is(lErr, worktree.ErrNoEntry) {
		t.Fatalf("failed-close added.txt left in non-atomic workspace: %v", lErr)
	}

	// 1b. Modifying an existing file via InstallPatchBareFiles when Filter.Convert Close() fails preserves pre-existing content!
	oldBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v1\n"))
	_ = objs.Persist(ctx, oldBlob)
	oldEnt, _ := object.NewEntry("mod.txt", object.ModeRegular, oldBlob)
	modOldTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{oldEnt})
	_ = objs.Persist(ctx, modOldTree)
	newModBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("v2\n"))
	_ = objs.Persist(ctx, newModBlob)
	newModEnt, _ := object.NewEntry("mod.txt", object.ModeRegular, newModBlob)
	modNewTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{newModEnt})
	_ = objs.Persist(ctx, modNewTree)
	modChanges, _ := diff.Trees(ctx, modOldTree, modNewTree, diff.DefaultTreeWalkOptions())
	modPatch, _ := patch.Build(ctx, modChanges, bOpts)
	innerModWS, _ := worktree.NewTreeWorkspace(object.SHA1, modOldTree, objs)
	modReport, err := patch.Apply(ctx, worktree.NewWorkspaceTargetSource(innerModWS), objs, modPatch, patch.DefaultApplyOptions())
	if err != nil {
		t.Fatalf("patch.Apply(mod): %v", err)
	}
	nonAtomicModWS := &nonAtomicTestWS{inner: innerModWS}
	_, err = worktree.InstallPatchBareFiles(ctx, nonAtomicModWS, modReport, worktree.BarePatchInstallOptions{
		Filter: apOpts1.Filter,
	})
	if !errors.Is(err, errFilterClose) || errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("InstallPatchBareFiles(Filter Close error) = %v, want %v without ErrStorageFailure", err, errFilterClose)
	}
	if prevMod, rErr := nonAtomicModWS.ReadFile(ctx, "mod.txt"); rErr != nil || string(prevMod) != "v1\n" {
		t.Fatalf("mod.txt after failed overwrite = (%q, %v), want (\"v1\\n\", nil)", prevMod, rErr)
	}

	// 2. Index validator rejection on plannedAfterIdx aborts BEFORE writing to non-atomic workspace.
	errIdxReject := errors.New("index validator rejected entry")
	idxWithValidator := index.New(object.SHA1)
	idxWithValidator.SetValidator(index.EntryValidatorFunc(func(path string, _ object.Mode, _ index.Stage) error {
		if path == "added.txt" {
			return errIdxReject
		}
		return nil
	}))
	innerWS2, _ := worktree.NewTreeWorkspace(object.SHA1, emptyTree, objs)
	nonAtomicWS2 := &nonAtomicTestWS{inner: innerWS2}
	wt2, err := worktree.Open(objs, refs, nonAtomicWS2, newMemIdxStore(object.SHA1, idxWithValidator, true))
	if err != nil {
		t.Fatal(err)
	}
	apOpts2 := worktree.DefaultApplyPatchOptions()
	apOpts2.Patch = builtPatch
	apOpts2.Apply.TargetProfile = patch.TargetIndexAndFiles
	if _, err := wt2.ApplyPatch(ctx, apOpts2); !errors.Is(err, errIdxReject) {
		t.Fatalf("ApplyPatch(index validator reject) = %v, want %v", err, errIdxReject)
	}
	if _, lErr := nonAtomicWS2.Lstat(ctx, "added.txt"); !errors.Is(lErr, worktree.ErrNoEntry) {
		t.Fatalf("ApplyPatch wrote added.txt into non-atomic workspace before checking plannedAfterIdx: %v", lErr)
	}
}
