package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestWorktreeViewsIsolationAndSharing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		for _, format := range []object.Format{object.SHA1, object.SHA256} {
			t.Run(backend.String()+"/"+format.String(), func(t *testing.T) {
				t.Parallel()
				commonDir, wt1Dir, wt2Dir := initGitdirLayout(t, backend)

				mainStore, err := gitdir.OpenReferences(ctx, commonDir, format, gitdir.ReferenceOptions{
					Backend:  backend,
					Files:    nativeFilesOptions(),
					Reftable: refreftable.DefaultOptions(),
				})
				if err != nil {
					t.Fatalf("Open main: %v", err)
				}
				wt1, err := mainStore.OpenWorktree(ctx, wt1Dir, "wt1")
				if err != nil {
					t.Fatalf("OpenWorktree wt1: %v", err)
				}
				wt2, err := gitdir.OpenReferences(ctx, commonDir, format, gitdir.ReferenceOptions{
					WorktreeDir: wt2Dir,
					WorktreeID:  "wt2",
					Backend:     backend,
					Files:       nativeFilesOptions(),
					Reftable:    refreftable.DefaultOptions(),
				})
				if err != nil {
					t.Fatalf("Open wt2: %v", err)
				}

				// REQ-reference-view-repository: newly opened repository requires no HEAD.
				if _, err := mainStore.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("empty repo Lookup(HEAD) err = %v, want ErrNotExist", err)
				}

				idA := sampleID(format, 0x11)
				idB := sampleID(format, 0x22)
				idC := sampleID(format, 0x33)
				idShared := sampleID(format, 0x44)
				idBisectShared := sampleID(format, 0x55)

				// Write shared refs and main private refs through mainStore.
				if _, err := mustLogStore(t, mainStore).UpdateWithLog(ctx, reflog.Batch{
					Updates: []reflog.BatchUpdate{
						{
							Name:    reference.MustNewName("HEAD"),
							Old:     reference.ExpectNoRef(),
							New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
							NoDeref: true,
							Log:     opt.Of(reflog.Input{Committer: sampleIdent(100), Message: "init main HEAD"}),
						},
						{
							Name: reference.MustNewName("refs/heads/main"),
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(idShared),
							Log:  opt.Of(reflog.Input{Committer: sampleIdent(100), Message: "init branch"}),
						},
						{
							// "refs/bisect" without trailing slash is a shared reference!
							Name: reference.MustNewName("refs/bisect"),
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(idBisectShared),
						},
						{
							Name: reference.MustNewName("refs/worktree/state"),
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(idA),
							Log:  opt.Of(reflog.Input{Committer: sampleIdent(101), Message: "main private"}),
						},
						{
							// Shared symref pointing to a private name resolves per-worktree!
							Name:    reference.MustNewName("refs/heads/follow-private"),
							Old:     reference.ExpectNoRef(),
							New:     reference.SetSymbolic(reference.MustNewName("refs/worktree/state")),
							NoDeref: true,
						},
					},
				}); err != nil {
					t.Fatalf("mainStore.UpdateWithLog: %v", err)
				}

				// In BackendFiles, also inject a private line into CommonDir/packed-refs
				// to prove REQ-reference-files-packed-private-read excludes it in linked views.
				if backend == gitdir.RefBackendFiles {
					packedContent := "# pack-refs with: peeled fully-peeled sorted \n" +
						idShared.String() + " refs/heads/main\n" +
						idA.String() + " refs/worktree/from-packed\n"
					if err := os.WriteFile(filepath.Join(commonDir, "packed-refs"), []byte(packedContent), 0o644); err != nil {
						t.Fatalf("write packed-refs: %v", err)
					}
				}

				// wt1 and wt2 must NOT see main's HEAD or refs/worktree/* (REQ-reference-view-private,
				// REQ-reference-files-packed-private-read, REQ-reftable-view-filter), while seeing shared refs.
				for _, view := range []*gitdir.ReferenceStore{wt1, wt2} {
					if _, err := view.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(err, reference.ErrNotExist) {
						t.Fatalf("linked view saw main HEAD: err=%v", err)
					}
					if _, err := view.Lookup(ctx, reference.MustNewName("refs/worktree/state")); !errors.Is(err, reference.ErrNotExist) {
						t.Fatalf("linked view saw main refs/worktree/state: err=%v", err)
					}
					if backend == gitdir.RefBackendFiles {
						if _, err := view.Lookup(ctx, reference.MustNewName("refs/worktree/from-packed")); !errors.Is(err, reference.ErrNotExist) {
							t.Fatalf("linked view leaked packed private ref: err=%v", err)
						}
					}
					gotShared, err := view.Lookup(ctx, reference.MustNewName("refs/bisect"))
					if err != nil || gotShared.TargetID() != idBisectShared {
						t.Fatalf("linked view Lookup(refs/bisect) = %v, %v", gotShared, err)
					}
				}

				// Populate distinct private refs in wt1 and wt2 (REQ-reference-view-two).
				if _, err := mustLogStore(t, wt1).UpdateWithLog(ctx, reflog.Batch{
					Updates: []reflog.BatchUpdate{
						{
							Name:    reference.MustNewName("HEAD"),
							Old:     reference.ExpectNoRef(),
							New:     reference.SetDirect(idB),
							NoDeref: true,
							Log:     opt.Of(reflog.Input{Committer: sampleIdent(200), Message: "wt1 detach"}),
						},
						{
							Name: reference.MustNewName("refs/worktree/state"),
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(idB),
							Log:  opt.Of(reflog.Input{Committer: sampleIdent(201), Message: "wt1 private"}),
						},
					},
				}); err != nil {
					t.Fatalf("wt1.UpdateWithLog: %v", err)
				}
				if _, err := wt2.Update(ctx, reference.Batch{
					Updates: []reference.Update{
						{
							Name: reference.MustNewName("refs/worktree/state"),
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(idC),
						},
						{
							Name: reference.MustNewName("refs/rewritten/onto"),
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(idC),
						},
					},
				}); err != nil {
					t.Fatalf("wt2.Update: %v", err)
				}

				// Resolving shared symref "refs/heads/follow-private" resolves to each view's own private value!
				for _, tc := range []struct {
					name string
					view *gitdir.ReferenceStore
					want object.ID
				}{
					{"main", mainStore, idA},
					{"wt1", wt1, idB},
					{"wt2", wt2, idC},
				} {
					res, err := reference.Resolve(ctx, tc.view, reference.MustNewName("refs/heads/follow-private"))
					if err != nil {
						t.Fatalf("%s Resolve(follow-private): %v", tc.name, err)
					}
					if res.ID != tc.want {
						t.Fatalf("%s Resolve(follow-private) = %s, want %s", tc.name, res.ID, tc.want)
					}
				}

				// Verify Each yields strictly sorted names with only the view's own private names.
				var wt1Names []string
				if err := wt1.Each(ctx, "", func(r reference.Ref) error {
					wt1Names = append(wt1Names, r.Name)
					return nil
				}); err != nil {
					t.Fatalf("wt1.Each: %v", err)
				}
				wantWT1 := []string{
					"HEAD",
					"refs/bisect",
					"refs/heads/follow-private",
					"refs/heads/main",
					"refs/worktree/state",
				}
				if !slices.Equal(wt1Names, wantWT1) {
					t.Fatalf("wt1.Each names = %v, want %v", wt1Names, wantWT1)
				}

				// Verify RefsForObject and HistoryNames isolate private refs per view.
				wt1Objs, err := mustObjectIndex(t, wt1).RefsForObject(ctx, idB)
				if err != nil {
					t.Fatalf("wt1.RefsForObject: %v", err)
				}
				if len(wt1Objs) != 2 || wt1Objs[0].String() != "HEAD" || wt1Objs[1].String() != "refs/worktree/state" {
					t.Fatalf("wt1.RefsForObject(idB) = %v, want [HEAD refs/worktree/state]", wt1Objs)
				}
				wt2Objs, err := mustObjectIndex(t, wt2).RefsForObject(ctx, idB)
				if err != nil || len(wt2Objs) != 0 {
					t.Fatalf("wt2.RefsForObject(idB) = %v, %v, want empty", wt2Objs, err)
				}

				histNames, err := mustLogStore(t, wt1).HistoryNames(ctx)
				if err != nil {
					t.Fatalf("wt1.HistoryNames: %v", err)
				}
				wantHist := []string{"HEAD", "refs/heads/main", "refs/worktree/state"}
				var gotHist []string
				for _, n := range histNames {
					gotHist = append(gotHist, n.String())
				}
				if !slices.Equal(gotHist, wantHist) {
					t.Fatalf("wt1.HistoryNames = %v, want %v", gotHist, wantHist)
				}
			})
		}
	}
}

func TestLinkedFilesCrossViewTransitionsDualHeadLogAndVerify(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	commonDir, wt1Dir, _ := initGitdirLayout(t, gitdir.RefBackendFiles)

	wt1, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
		WorktreeDir: wt1Dir,
		WorktreeID:  "wt1",
		Backend:     gitdir.RefBackendFiles,
		Files:       nativeFilesOptions(),
	})
	if err != nil {
		t.Fatalf("Open wt1: %v", err)
	}

	id1 := sampleID(object.SHA1, 0x11)
	id2 := sampleID(object.SHA1, 0x22)
	id3 := sampleID(object.SHA1, 0x33)

	// Install shared refs/heads/main, shared refs/worktree, and linked HEAD -> refs/heads/main.
	if _, err := wt1.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/heads/main"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(id1),
			},
			{
				Name: reference.MustNewName("refs/worktree"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(id1),
			},
			{
				Name:    reference.MustNewName("HEAD"),
				Old:     reference.ExpectNoRef(),
				New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
				NoDeref: true,
			},
		},
	}); err != nil {
		t.Fatalf("setup wt1: %v", err)
	}

	// Creating private refs/worktree/x while shared refs/worktree exists must fail with NameConflict.
	_, err = wt1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/worktree/x"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(id2),
		}},
	})
	if !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("expected ErrNameConflict across shared/private files bricks, got %v", err)
	}

	// Atomic-ordered cross-view D/F swap in one batch: delete shared refs/worktree + create private refs/worktree/x!
	if _, err := wt1.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/worktree/x"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(id2),
			},
			{
				Name: reference.MustNewName("refs/worktree"),
				Old:  reference.ExpectID(id1),
				New:  reference.Delete(),
			},
		},
	}); err != nil {
		t.Fatalf("cross-view D/F swap failed: %v", err)
	}

	// Updating HEAD (dereferencing to shared refs/heads/main) with opt-in TrackedSymref writes logs in BOTH CommonDir and WorktreeDir.
	headName := reference.MustNewName("HEAD")
	headMsg := "commit via linked HEAD"
	if _, err := mustLogStore(t, wt1).UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headName),
		Updates: []reflog.BatchUpdate{{
			Name: headName,
			Old:  reference.ExpectID(id1),
			New:  reference.SetDirect(id2),
			Log: opt.Of(reflog.Input{
				Committer:     sampleIdent(300),
				Message:       "branch msg",
				SymrefMessage: opt.Of(headMsg),
			}),
		}},
	}); err != nil {
		t.Fatalf("linked HEAD deref update: %v", err)
	}
	branchHist, err := mustLogStore(t, wt1).History(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || len(branchHist) != 1 || branchHist[0].Message != "branch msg" {
		t.Fatalf("shared branch history = %v, %v", branchHist, err)
	}
	headHist, err := mustLogStore(t, wt1).History(ctx, headName)
	if err != nil || len(headHist) != 1 || headHist[0].Message != headMsg {
		t.Fatalf("linked HEAD history = %v, %v", headHist, err)
	}

	// Inject an outside obstruction at wt1/logs/HEAD/.DS_Store after removing wt1/logs/HEAD
	// so dual-log installation fails and rolls back shared refs/heads/main + its log!
	wtHeadLog := filepath.Join(wt1Dir, "logs", "HEAD")
	if err := os.Remove(wtHeadLog); err != nil {
		t.Fatalf("remove wt1 logs/HEAD: %v", err)
	}
	if err := os.MkdirAll(wtHeadLog, 0o755); err != nil {
		t.Fatalf("mkdir wt1 logs/HEAD: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtHeadLog, ".DS_Store"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write obstruction: %v", err)
	}

	_, err = mustLogStore(t, wt1).UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headName),
		Updates: []reflog.BatchUpdate{{
			Name: headName,
			Old:  reference.ExpectID(id2),
			New:  reference.SetDirect(id3),
			Log: opt.Of(reflog.Input{
				Committer: sampleIdent(400),
				Message:   "must roll back",
			}),
		}},
	})
	if !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("expected ErrStorageFailure on obstructed linked HEAD log, got %v", err)
	}
	curMain, err := wt1.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || curMain.TargetID() != id2 {
		t.Fatalf("shared branch not rolled back: %v, %v", curMain, err)
	}
	branchHistAfter, err := mustLogStore(t, wt1).History(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || len(branchHistAfter) != 1 {
		t.Fatalf("shared branch log not rolled back: %v, %v", branchHistAfter, err)
	}

	// PhysicalViewSpec exposes private and shared files views with "worktrees/wt1/" qualification.
	if err := os.WriteFile(filepath.Join(wt1Dir, "HEAD"), []byte("ref: refs/tags/not-a-branch\n"), 0o644); err != nil {
		t.Fatalf("corrupt linked HEAD: %v", err)
	}
	spec := mustPhysicalViewProvider(t, wt1).PhysicalViewSpec()
	if spec.Private == nil || spec.Shared == nil || spec.QualifyPrivate == nil || spec.SharedUnexamined != "<common>" {
		t.Fatalf("wt1 PhysicalViewSpec = %+v, want Private/Shared/QualifyPrivate/<common>", spec)
	}
	if gotQ := spec.QualifyPrivate("HEAD"); gotQ != "worktrees/wt1/HEAD" {
		t.Fatalf("QualifyPrivate(HEAD) = %q, want worktrees/wt1/HEAD", gotQ)
	}
	privFI, ok := reference.UnwrapAs[files.PhysicalInspector](spec.Private)
	if !ok {
		t.Fatalf("expected files.PhysicalInspector on spec.Private (%T)", spec.Private)
	}
	var sawHead bool
	if err := privFI.WalkPhysical(ctx, &files.PhysicalVisitor{
		OnRootRegular: func(relPath string, data []byte) {
			if spec.QualifyPrivate(relPath) == "worktrees/wt1/HEAD" && string(data) == "ref: refs/tags/not-a-branch\n" {
				sawHead = true
			}
		},
	}); err != nil {
		t.Fatalf("privFI.WalkPhysical: %v", err)
	}
	if !sawHead {
		t.Fatalf("expected WalkPhysical on spec.Private to inspect worktrees/wt1/HEAD")
	}
}

func TestLinkedReftableCrossStackOrderingTrailingHeadLogAndRefusedSwap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	commonDir, wt1Dir, _ := initGitdirLayout(t, gitdir.RefBackendReftable)

	mainStore, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
		Backend:  gitdir.RefBackendReftable,
		Reftable: refreftable.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("Open main: %v", err)
	}
	wt1, err := mainStore.OpenWorktree(ctx, wt1Dir, "wt1")
	if err != nil {
		t.Fatalf("OpenWorktree wt1: %v", err)
	}

	// Check stated properties (REQ-reftable-groups, REQ-reftable-list-property, REQ-reftable-transition-refused).
	mainProps, hasMainProps := reference.PropertiesOf(mainStore)
	if !hasMainProps || mainProps.AtomicScope != reference.AtomicWholeStore || !mainProps.ScanSnapshot || len(mainProps.RefusedTransitions) != 0 {
		t.Fatalf("main reftable Properties = (%+v, %v)", mainProps, hasMainProps)
	}
	wtProps, hasWTProps := reference.PropertiesOf(wt1)
	if !hasWTProps || wtProps.AtomicScope != reference.AtomicPerStack || wtProps.ScanSnapshot ||
		!slices.Equal(wtProps.RefusedTransitions, []reference.RefusedTransition{reference.TransitionCrossStackSwap}) {
		t.Fatalf("linked reftable Properties = (%+v, %v)", wtProps, hasWTProps)
	}

	id1 := sampleID(object.SHA1, 0x11)
	id2 := sampleID(object.SHA1, 0x22)
	id3 := sampleID(object.SHA1, 0x33)

	// Setup: linked HEAD -> refs/heads/main (id1), private refs/worktree/x (id1).
	if _, err := wt1.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/heads/main"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(id1),
			},
			{
				Name:    reference.MustNewName("HEAD"),
				Old:     reference.ExpectNoRef(),
				New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
				NoDeref: true,
			},
			{
				Name: reference.MustNewName("refs/worktree/x"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(id1),
			},
		},
	}); err != nil {
		t.Fatalf("initial wt1 setup: %v", err)
	}

	countTables := func(dir string) int {
		b, err := os.ReadFile(filepath.Join(dir, "reftable", "tables.list"))
		if err != nil {
			t.Fatalf("read tables.list: %v", err)
		}
		names, err := reftable.ParseTablesList(b)
		if err != nil {
			t.Fatalf("parse tables.list: %v", err)
		}
		return len(names)
	}

	privTablesBefore := countTables(wt1Dir)

	// Private-first + trailing HEAD log publication (REQ-reftable-cross-stack, REQ-reftable-other-log-step):
	// Deleting private refs/worktree/x and creating shared refs/worktree forces private-first
	// reference publication, while updating HEAD -> shared refs/heads/main with a log requires
	// private's HEAD history entry to be published in a trailing log-only table AFTER shared!
	headSym := reference.MustNewName("HEAD")
	if _, err := mustLogStore(t, wt1).UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(headSym),
		Updates: []reflog.BatchUpdate{
			{
				Name: reference.MustNewName("refs/worktree"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(id2),
			},
			{
				Name: reference.MustNewName("refs/worktree/x"),
				Old:  reference.ExpectID(id1),
				New:  reference.Delete(),
			},
			{
				Name: headSym,
				Old:  reference.ExpectID(id1),
				New:  reference.SetDirect(id2),
				Log:  opt.Of(reflog.Input{Committer: sampleIdent(500), Message: "cross-stack trailing log"}),
			},
		},
	}); err != nil {
		t.Fatalf("private-first + trailing HEAD log batch: %v", err)
	}

	privTablesAfter := countTables(wt1Dir)
	if gotDelta := privTablesAfter - privTablesBefore; gotDelta != 2 {
		t.Fatalf("private stack table delta = %d, want 2 (ref step + trailing HEAD log step)", gotDelta)
	}
	headLogs, err := mustLogStore(t, wt1).History(ctx, reference.MustNewName("HEAD"))
	if err != nil || len(headLogs) != 1 || headLogs[0].NewID != id2 {
		t.Fatalf("HEAD history after trailing step = %+v, %v", headLogs, err)
	}

	// Prepare bidirectional cross-stack swap state:
	// currently shared refs/worktree exists; also create private refs/bisect/x.
	if _, err := wt1.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: reference.MustNewName("refs/bisect/x"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(id2),
		}},
	}); err != nil {
		t.Fatalf("setup refs/bisect/x: %v", err)
	}

	// Bidirectional swap: replace shared refs/worktree -> shared refs/bisect AND
	// private refs/bisect/x -> private refs/worktree/x.
	// Non-partial batch MUST fail before PhasePrepared with ErrNameConflict (REQ-reftable-transition-refused).
	preparedCalled := false
	abortedCalled := false
	swapUpdates := []reference.Update{
		{
			Name: reference.MustNewName("refs/worktree"),
			Old:  reference.ExpectID(id2),
			New:  reference.Delete(),
		},
		{
			Name: reference.MustNewName("refs/bisect"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(id3),
		},
		{
			Name: reference.MustNewName("refs/bisect/x"),
			Old:  reference.ExpectID(id2),
			New:  reference.Delete(),
		},
		{
			Name: reference.MustNewName("refs/worktree/x"),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(id3),
		},
	}
	_, err = wt1.Update(ctx, reference.Batch{
		Updates: swapUpdates,
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				preparedCalled = true
			}
			if ev.Phase == reference.PhaseAborted {
				abortedCalled = true
			}
			return nil
		}),
	})
	if !errors.Is(err, reference.ErrNameConflict) {
		t.Fatalf("bidirectional cross-stack swap err = %v, want ErrNameConflict", err)
	}
	if preparedCalled || !abortedCalled {
		t.Fatalf("callback phases: prepared=%v aborted=%v, want false, true", preparedCalled, abortedCalled)
	}

	// Partial batch (Partial: true) rejects the conflicting creation with ErrNameConflict
	// and applies the remaining conflict-free subset (REQ-reference-batch-partial-kinds).
	pRes, err := wt1.Update(ctx, reference.Batch{
		Updates: swapUpdates,
		Partial: true,
	})
	if err != nil {
		t.Fatalf("partial bidirectional cross-stack swap: %v", err)
	}
	if len(pRes.Outcomes) != 4 || pRes.Outcomes[3].Applied || !errors.Is(pRes.Outcomes[3].Kind, reference.ErrNameConflict) {
		t.Fatalf("partial swap outcomes = %+v", pRes.Outcomes)
	}
	if !pRes.Outcomes[0].Applied || !pRes.Outcomes[1].Applied || !pRes.Outcomes[2].Applied {
		t.Fatalf("expected first 3 updates applied in partial swap, got %+v", pRes.Outcomes)
	}
}

func TestZeroValidatorGitdirCoLocationAndCustomPrivateNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := sampleID(object.SHA1, 0x91)
	id2 := sampleID(object.SHA1, 0x92)

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		t.Run("co-location and opt-in validator/"+backend.String(), func(t *testing.T) {
			t.Parallel()
			commonDir, wt1Dir, _ := initGitdirLayout(t, backend)

			// Populate standard co-located .git directories and metadata files.
			// Make objects/pack unreadable (when non-root) so failing to prune "objects" in O(1)
			// during Each or VerifyPhysical fails with EACCES instead of walking objects/**!
			for _, sub := range []string{"objects/pack", "hooks", "info"} {
				if err := os.MkdirAll(filepath.Join(commonDir, sub), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			packSub := filepath.Join(commonDir, "objects", "pack")
			if err := os.WriteFile(filepath.Join(packSub, "pack-dummy.idx"), []byte("not-a-ref\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if os.Geteuid() != 0 {
				if err := os.Chmod(packSub, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(packSub, 0o755) })
			}
			for _, meta := range []string{"config", "index", "FETCH_HEAD", "description"} {
				if err := os.WriteFile(filepath.Join(commonDir, meta), []byte("metadata\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			store, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				Backend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			if store.Validator() != nil {
				t.Fatalf("default gitdir.OpenReferences Validator() = %v, want nil", store.Validator())
			}

			// With Validator == nil, HEAD -> refs/custom/bad..name and refs/custom/bad..name are admitted,
			// while an opt-in strict validator rejects them when explicitly bound.
			head := reference.MustNewName("HEAD")
			unusual := reference.MustNewName("refs/custom/bad..name")

			strictStore := store.BindValidator(newStrictTestValidator())
			if _, err := strictStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(unusual)}},
			}); !errors.Is(err, reference.ErrInvalidNewValue) {
				t.Fatalf("strictStore HEAD -> refs/custom/bad..name = %v, want ErrInvalidNewValue", err)
			}
			if _, err := strictStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: unusual, New: reference.SetDirect(id1)}},
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("strictStore refs/custom/bad..name = %v, want ErrInvalidName", err)
			}

			if _, err := store.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: head, NoDeref: true, New: reference.SetSymbolic(unusual)},
					{Name: unusual, New: reference.SetDirect(id2)},
				},
			}); err != nil {
				t.Fatalf("zero-validator Update: %v", err)
			}

			if backend == gitdir.RefBackendFiles {
				// Structural IgnorePath protects co-located .git metadata across Lookup, Update, and History* even when Validator == nil.
				for _, meta := range []string{"config", "index", "FETCH_HEAD", "objects/info/packs"} {
					metaName := reference.MustNewName(meta)
					if _, err := store.Lookup(ctx, metaName); !errors.Is(err, reference.ErrInvalidName) {
						t.Fatalf("BackendFiles Lookup(%q) = %v, want ErrInvalidName", meta, err)
					}
					if _, err := store.Update(ctx, reference.Batch{
						Updates: []reference.Update{{Name: metaName, New: reference.SetDirect(id1)}},
					}); !errors.Is(err, reference.ErrInvalidName) {
						t.Fatalf("BackendFiles Update(%q) = %v, want ErrInvalidName", meta, err)
					}
					if _, err := mustLogStore(t, store).DeleteHistory(ctx, reflog.DeleteRequest{
						Name:      metaName,
						RemoveAll: true,
						DeleteRef: true,
					}); !errors.Is(err, reference.ErrInvalidName) {
						t.Fatalf("BackendFiles DeleteHistory(%q) = %v, want ErrInvalidName", meta, err)
					}
				}
				if gotCfg, rErr := os.ReadFile(filepath.Join(commonDir, "config")); rErr != nil || string(gotCfg) != "metadata\n" {
					t.Fatalf(".git/config modified: (%q, %v)", gotCfg, rErr)
				}
			}

			// Co-located .git/objects, .git/config, .git/index, FETCH_HEAD are ignored by Each.
			var gotNames []string
			if err := store.Each(ctx, "", func(r reference.Ref) error {
				if r.Broken {
					t.Fatalf("unexpected Broken ref %+v", r)
				}
				gotNames = append(gotNames, r.Name)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(gotNames, []string{"HEAD", "refs/custom/bad..name"}) {
				t.Fatalf("Each = %v, want [HEAD refs/custom/bad..name]", gotNames)
			}

			// Caller-supplied Files.ExcludeNames / Reftable.ExcludeNames are preserved and combined
			// across both main worktree and OpenWorktree views.
			excludeInternal := func(n reference.Name) bool {
				return strings.HasPrefix(n.String(), "refs/internal/") || n.String() == "AUTO_MERGE"
			}
			hiddenShared := reference.MustNewName("refs/internal/secret")
			hiddenPriv := reference.MustNewName("AUTO_MERGE")
			if _, err := store.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: hiddenShared, New: reference.SetDirect(id1)},
					{Name: hiddenPriv, New: reference.SetDirect(id1)},
				},
			}); err != nil {
				t.Fatalf("seed hidden refs: %v", err)
			}
			exOpts := gitdir.DefaultReferenceOptions()
			exOpts.Backend = backend
			exOpts.Files.ExcludeNames = excludeInternal
			exOpts.Reftable.ExcludeNames = excludeInternal
			mainEx, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, exOpts)
			if err != nil {
				t.Fatal(err)
			}
			wtEx, err := mainEx.OpenWorktree(ctx, wt1Dir, "wt1")
			if err != nil {
				t.Fatal(err)
			}
			// Seed AUTO_MERGE in wt1's private store as well before opening wtEx so
			// ExcludeNames hides AUTO_MERGE in both mainEx and wtEx!
			wtSeed, err := store.OpenWorktree(ctx, wt1Dir, "wt1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := wtSeed.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: hiddenPriv, New: reference.SetDirect(id1)}},
			}); err != nil {
				t.Fatalf("seed wt1 AUTO_MERGE: %v", err)
			}
			for _, view := range []*gitdir.ReferenceStore{mainEx, wtEx} {
				for _, hidden := range []reference.Name{hiddenShared, hiddenPriv} {
					if _, err := view.Lookup(ctx, hidden); !errors.Is(err, reference.ErrNotExist) {
						t.Fatalf("Lookup(%s) with ExcludeNames = %v, want ErrNotExist", hidden, err)
					}
					if _, err := view.Update(ctx, reference.Batch{
						Updates: []reference.Update{{Name: hidden, New: reference.SetDirect(id2)}},
					}); !errors.Is(err, reference.ErrInvalidName) {
						t.Fatalf("Update(%s) with ExcludeNames = %v, want ErrInvalidName", hidden, err)
					}
				}
				if err := view.Each(ctx, "", func(r reference.Ref) error {
					if excludeInternal(reference.RawName(r.Name)) {
						t.Fatalf("Each exposed excluded ref %q", r.Name)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}

			// Custom Options.PrivateNames partitions refs/session/* per worktree while sharing refs/worktree/*.
			wtCustom1, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				WorktreeDir:  wt1Dir,
				WorktreeID:   "wt1",
				Backend:      backend,
				PrivateNames: func(n reference.Name) bool { return strings.HasPrefix(n.String(), "refs/session/") },
			})
			if err != nil {
				t.Fatal(err)
			}
			mainCustom, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				Backend:      backend,
				PrivateNames: func(n reference.Name) bool { return strings.HasPrefix(n.String(), "refs/session/") },
			})
			if err != nil {
				t.Fatal(err)
			}

			sessionRef := reference.MustNewName("refs/session/current")
			sharedWT := reference.MustNewName("refs/worktree/shared")
			if _, err := wtCustom1.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: sessionRef, New: reference.SetDirect(id1)},
					{Name: sharedWT, New: reference.SetDirect(id2)},
				},
			}); err != nil {
				t.Fatalf("wtCustom1.Update: %v", err)
			}
			if _, err := mainCustom.Lookup(ctx, sessionRef); !errors.Is(err, reference.ErrNotExist) {
				t.Fatalf("mainCustom saw wtCustom1 private refs/session/current: %v", err)
			}
			if val, err := mainCustom.Lookup(ctx, sharedWT); err != nil || val.TargetID() != id2 {
				t.Fatalf("mainCustom.Lookup(refs/worktree/shared) = (%v, %v), want %s", val, err, id2)
			}
		})
	}
}

func TestNativeUpdateRefNonMemberSymbolicChains(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	id1 := sampleID(object.SHA1, 0x11)
	id2 := sampleID(object.SHA1, 0x22)
	id3 := sampleID(object.SHA1, 0x33)

	head := reference.MustNewName("HEAD")
	foo := reference.MustNewName("foo")
	mainRef := reference.MustNewName("refs/heads/main")
	nativeVal := newNonMemberUpdateTestValidator()

	for _, isLinkedWorktree := range []bool{false, true} {
		mode := "main"
		if isLinkedWorktree {
			mode = "linked-worktree"
		}
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			commonDir, wt1Dir, _ := initGitdirLayout(t, gitdir.RefBackendFiles)

			fBaseOpts := nativeFilesOptions()
			fBaseOpts.Validator = nativeVal
			base, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				Backend: gitdir.RefBackendFiles,
				Files:   fBaseOpts,
			})
			if err != nil {
				t.Fatal(err)
			}
			view := base
			if isLinkedWorktree {
				view, err = base.OpenWorktree(ctx, wt1Dir, "wt1")
				if err != nil {
					t.Fatal(err)
				}
			}

			// 1. Seed non-member <common>/foo = id1, then set HEAD -> Symbolic("foo")
			// with NoDeref + Log and verify HEAD's reflog resolves NewID through "foo" to id1.
			if _, err := view.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: foo, Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)}},
			}); err != nil {
				t.Fatalf("seed foo: %v", err)
			}
			logSetSym := reflog.Input{Committer: sampleIdent(10), Message: "point-head-to-foo"}
			if _, err := mustLogStore(t, view).UpdateWithLog(ctx, reflog.Batch{
				Updates: []reflog.BatchUpdate{{
					Name:    head,
					NoDeref: true,
					Old:     reference.ExpectNoRef(),
					New:     reference.SetSymbolic(foo),
					Log:     opt.Of(logSetSym),
				}},
			}); err != nil {
				t.Fatalf("set HEAD -> foo: %v", err)
			}
			headLogs, err := mustLogStore(t, view).History(ctx, head)
			if err != nil || len(headLogs) != 1 || headLogs[0].NewID != id1 {
				t.Fatalf("History(HEAD) after SetSymbolic(foo) = (%+v, %v), want 1 entry with NewID=%s", headLogs, err, id1)
			}

			// 2. NoDeref Direct expectation under ProfileNativeUpdateRef compares against
			// the symbolic chain's resolved ID through non-member "foo".
			if _, err := view.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name:    head,
					NoDeref: true,
					Old:     reference.ExpectID(id2),
					New:     reference.SetSymbolic(foo),
				}},
			}); !errors.Is(err, reference.ErrWrongOldValue) {
				t.Fatalf("NoDeref ExpectID(id2) on HEAD -> foo = %v, want ErrWrongOldValue", err)
			}
			if _, err := view.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name:    head,
					NoDeref: true,
					Old:     reference.ExpectID(id1),
					New:     reference.SetSymbolic(foo),
				}},
			}); err != nil {
				t.Fatalf("NoDeref ExpectID(id1) on HEAD -> foo failed: %v", err)
			}

			// 3. Dereferenced update on HEAD -> foo updates <common>/foo (id1 -> id2)
			// and records id1 -> id2 in both logs/foo and logs/HEAD.
			logDeref := reflog.Input{Committer: sampleIdent(20), Message: "advance-via-head"}
			if _, err := mustLogStore(t, view).UpdateWithLog(ctx, reflog.Batch{
				TrackedSymref: opt.Of(head),
				Updates: []reflog.BatchUpdate{{
					Name: head,
					Old:  reference.ExpectID(id1),
					New:  reference.SetDirect(id2),
					Log:  opt.Of(logDeref),
				}},
			}); err != nil {
				t.Fatalf("dereferenced Update(HEAD -> foo): %v", err)
			}
			if hv, err := view.Lookup(ctx, head); err != nil || !hv.IsSymbolic() || hv.Target() != foo {
				t.Fatalf("Lookup(HEAD) = (%v, %v), want Symbolic(foo)", hv, err)
			}
			if fv, err := view.Lookup(ctx, foo); err != nil || !fv.IsDirect() || fv.TargetID() != id2 {
				t.Fatalf("Lookup(foo) = (%v, %v), want Direct(%s)", fv, err, id2)
			}
			fooLogs, err := mustLogStore(t, view).History(ctx, foo)
			if err != nil || len(fooLogs) != 1 || fooLogs[0].OldID != id1 || fooLogs[0].NewID != id2 {
				t.Fatalf("History(foo) = (%+v, %v), want [%s -> %s]", fooLogs, err, id1, id2)
			}
			headLogs, err = mustLogStore(t, view).History(ctx, head)
			if err != nil || len(headLogs) != 2 || headLogs[0].OldID != id1 || headLogs[0].NewID != id2 {
				t.Fatalf("History(HEAD) = (%+v, %v), want entry[0] %s -> %s", headLogs, err, id1, id2)
			}

			// 4. Multi-hop chain through multiple non-member hops (HEAD -> foo -> bar -> refs/heads/main)
			// follows the entire chain rather than clobbering <common>/foo or <common>/bar, and detects cycles.
			bar := reference.MustNewName("bar")
			if _, err := view.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
					{Name: bar, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef)},
					{Name: foo, NoDeref: true, Old: reference.ExpectID(id2), New: reference.SetSymbolic(bar)},
				},
			}); err != nil {
				t.Fatalf("seed foo -> bar -> refs/heads/main: %v", err)
			}
			if _, err := view.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: head,
					Old:  reference.ExpectID(id2),
					New:  reference.SetDirect(id3),
				}},
			}); err != nil {
				t.Fatalf("multi-hop Update(HEAD -> foo -> bar -> refs/heads/main): %v", err)
			}
			if fv, err := view.Lookup(ctx, foo); err != nil || !fv.IsSymbolic() || fv.Target() != bar {
				t.Fatalf("foo clobbered on multi-hop update: (%v, %v), want Symbolic(bar)", fv, err)
			}
			if bv, err := view.Lookup(ctx, bar); err != nil || !bv.IsSymbolic() || bv.Target() != mainRef {
				t.Fatalf("bar clobbered on multi-hop update: (%v, %v), want Symbolic(refs/heads/main)", bv, err)
			}
			if mv, err := view.Lookup(ctx, mainRef); err != nil || !mv.IsDirect() || mv.TargetID() != id3 {
				t.Fatalf("Lookup(refs/heads/main) = (%v, %v), want Direct(%s)", mv, err, id3)
			}

			if _, err := view.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name:    foo,
					NoDeref: true,
					New:     reference.SetSymbolic(head),
				}},
			}); err != nil {
				t.Fatalf("set foo -> HEAD cycle: %v", err)
			}
			if _, err := view.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: head,
					New:  reference.SetDirect(id1),
				}},
			}); !errors.Is(err, reference.ErrUnresolvable) || !errors.Is(err, reference.ErrCycle) {
				t.Fatalf("Update on HEAD -> foo -> HEAD cycle = %v, want ErrUnresolvable/ErrCycle", err)
			}
		})
	}
}

func TestGitdirZeroOptionVsOptInSymrefAndSharedTrailingOverlayLogs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := sampleID(object.SHA1, 0x11)
	id2 := sampleID(object.SHA1, 0x22)
	id3 := sampleID(object.SHA1, 0x33)

	// 1. Zero-option gitdir.OpenReferences has nil TrackedSymref & RetargetSymref; opting in on Options propagates to OpenWorktree.
	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		t.Run("zero-vs-opt-in/"+backend.String(), func(t *testing.T) {
			t.Parallel()
			commonDir, wt1Dir, _ := initGitdirLayout(t, backend)
			zeroMain, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				Backend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			zProps := mustLogProps(t, zeroMain).ReflogProperties()
			if !zProps.TrackedSymref.IsZero() || !zProps.RetargetSymref.IsZero() {
				t.Fatalf("zero-option ReflogProperties() = %+v, want zero TrackedSymref and RetargetSymref", zProps)
			}
			head := reference.MustNewName("HEAD")
			main := reference.MustNewName("refs/heads/main")
			trunk := reference.MustNewName("refs/heads/trunk")
			if err := reflog.Apply(ctx, zeroMain,
				reflog.BatchUpdate{Name: head, NoDeref: true, New: reference.SetSymbolic(main)},
				reflog.BatchUpdate{Name: main, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: sampleIdent(10), Message: "init"})},
			); err != nil {
				t.Fatal(err)
			}
			if err := reflog.Apply(ctx, zeroMain, reflog.BatchUpdate{
				Name: main,
				Old:  reference.ExpectID(id1),
				New:  reference.SetDirect(id2),
				Log:  opt.Of(reflog.Input{Committer: sampleIdent(20), Message: "advance"})},
			); err != nil {
				t.Fatal(err)
			}
			if has, err := mustLogStore(t, zeroMain).HasHistory(ctx, head); err != nil || has {
				t.Fatalf("zero-option Update created HEAD history: has=%v err=%v", has, err)
			}
			if _, err := mustLogStore(t, zeroMain).TransferHistory(ctx, reflog.TransferRequest{
				Source:      main,
				Destination: trunk,
				Committer:   sampleIdent(30),
				Message:     "",
			}); err != nil {
				t.Fatal(err)
			}
			if hVal, err := zeroMain.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != main {
				t.Fatalf("zero-option TransferHistory retargeted HEAD: (%v, %v)", hVal, err)
			}

			// Re-open with opt-in TrackedSymref/RetargetSymref = HEAD and verify OpenWorktree inherits them!
			optFiles := nativeFilesOptions()
			optFiles.TrackedSymref = head
			optFiles.RetargetSymref = head
			optReftable := refreftable.DefaultOptions()
			optReftable.TrackedSymref = head
			optReftable.RetargetSymref = head
			optMain, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				Backend:  backend,
				Files:    optFiles,
				Reftable: optReftable,
			})
			if err != nil {
				t.Fatal(err)
			}
			wt1, err := optMain.OpenWorktree(ctx, wt1Dir, "wt1")
			if err != nil {
				t.Fatal(err)
			}
			wtProps := mustLogProps(t, wt1).ReflogProperties()
			if wtProps.TrackedSymref != head || wtProps.RetargetSymref != head {
				t.Fatalf("OpenWorktree ReflogProperties() = %+v, want inherited HEAD", wtProps)
			}
			if err := reference.Apply(ctx, wt1, reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(trunk)}); err != nil {
				t.Fatal(err)
			}
			if err := reflog.Apply(ctx, wt1, reflog.BatchUpdate{
				Name: trunk,
				Old:  reference.ExpectID(id2),
				New:  reference.SetDirect(id3),
				Log:  opt.Of(reflog.Input{Committer: sampleIdent(40), Message: "wt advance"}),
			}); err != nil {
				t.Fatal(err)
			}
			if wtHeadHist, err := mustLogStore(t, wt1).History(ctx, head); err != nil || len(wtHeadHist) != 1 || wtHeadHist[0].Message != "wt advance" {
				t.Fatalf("wt1 inherited TrackedSymref history = (%+v, %v)", wtHeadHist, err)
			}
			renamed := reference.MustNewName("refs/heads/renamed")
			if _, err := mustLogStore(t, wt1).TransferHistory(ctx, reflog.TransferRequest{
				Source:          trunk,
				Destination:     renamed,
				Committer:       sampleIdent(50),
				Message:         "Branch: renamed refs/heads/trunk to refs/heads/renamed",
				RecordSymrefLog: true,
			}); err != nil {
				t.Fatal(err)
			}
			if hVal, err := wt1.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != renamed {
				t.Fatalf("wt1 inherited RetargetSymref HEAD = (%v, %v), want Symbolic(%s)", hVal, err, renamed)
			}
			wtProps = mustLogProps(t, wt1).ReflogProperties()
			if wtProps.TrackedSymref != head || wtProps.RetargetSymref != head {
				t.Fatalf("wt1.ReflogProperties() lost private HEAD symrefs: %+v", wtProps)
			}
			if backend == gitdir.RefBackendFiles {
				privF, sharedF := wt1.FilesStores()
				if privF.ReflogProperties().TrackedSymref.IsZero() || !sharedF.ReflogProperties().TrackedSymref.IsZero() {
					t.Fatalf("wt1.FilesStores() ReflogProperties mismatch: priv=%+v shared=%+v", privF.ReflogProperties(), sharedF.ReflogProperties())
				}
			} else {
				privR, sharedR := wt1.ReftableStores()
				if privR.ReflogProperties().TrackedSymref.IsZero() || !sharedR.ReflogProperties().TrackedSymref.IsZero() {
					t.Fatalf("wt1.ReftableStores() ReflogProperties mismatch: priv=%+v shared=%+v", privR.ReflogProperties(), sharedR.ReflogProperties())
				}
			}
		})
	}

	// 2. Linked reftable worktree sharedFirst + trailing shared TrackedSymref log step (REQ-reftable-cross-stack, REQ-reftable-other-log-step):
	// Deleting shared refs/worktree and creating private refs/worktree/x forces sharedFirst=true;
	// simultaneously updating private refs/worktree/active tracked by shared refs/Symbolic/current
	// defers refs/Symbolic/current's log to a trailing log-only table on the shared stack (shared table delta = 2).
	commonDir, wt1RtDir, _ := initGitdirLayout(t, gitdir.RefBackendReftable)
	sharedSym := reference.MustNewName("refs/Symbolic/current")
	privActive := reference.MustNewName("refs/worktree/active")
	sharedBlocking := reference.MustNewName("refs/worktree")
	privCreated := reference.MustNewName("refs/worktree/x")

	rtSharedSymOpts := refreftable.DefaultOptions()
	rtSharedSymOpts.TrackedSymref = sharedSym
	mainStore, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
		Backend:  gitdir.RefBackendReftable,
		Reftable: rtSharedSymOpts,
	})
	if err != nil {
		t.Fatal(err)
	}
	wt1, err := mainStore.OpenWorktree(ctx, wt1RtDir, "wt1")
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, wt1,
		reference.Update{Name: sharedSym, NoDeref: true, New: reference.SetSymbolic(privActive)},
		reference.Update{Name: sharedBlocking, New: reference.SetDirect(id1)},
	); err != nil {
		t.Fatal(err)
	}
	countSharedTables := func() int {
		raw, rErr := os.ReadFile(filepath.Join(commonDir, "reftable", "tables.list"))
		if rErr != nil {
			t.Fatal(rErr)
		}
		return len(strings.Split(strings.TrimSpace(string(raw)), "\n"))
	}
	sharedBefore := countSharedTables()
	if _, err := mustLogStore(t, wt1).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: sharedBlocking, Old: reference.ExpectID(id1), New: reference.Delete()},
			{Name: privCreated, Old: reference.ExpectNoRef(), New: reference.SetDirect(id2)},
			{Name: privActive, Old: reference.ExpectNoRef(), New: reference.SetDirect(id3), Log: opt.Of(reflog.Input{Committer: sampleIdent(60), Message: "activate private"})},
		},
	}); err != nil {
		t.Fatalf("sharedFirst + trailing shared TrackedSymref log batch: %v", err)
	}
	sharedAfter := countSharedTables()
	if gotDelta := sharedAfter - sharedBefore; gotDelta != 2 {
		t.Fatalf("shared stack table delta = %d, want 2 (shared ref step + trailing shared TrackedSymref log step)", gotDelta)
	}
	symHist, err := mustLogStore(t, wt1).History(ctx, sharedSym)
	if err != nil || len(symHist) != 1 || symHist[0].NewID != id3 || symHist[0].Message != "activate private" {
		t.Fatalf("shared TrackedSymref history after trailing step = (%+v, %v)", symHist, err)
	}
}

func TestMultiTenantNamespaceAcrossStoreBricksAndGitdir(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-architecture-compose",
		"REQ-reference-namespace-prefix",
		"REQ-reference-namespace-isolation",
	)

	ctx := context.Background()
	idA1 := sampleID(object.SHA1, 0x71)
	idA2 := sampleID(object.SHA1, 0x72)
	idB1 := sampleID(object.SHA1, 0x81)
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	devRef := reference.MustNewName("refs/heads/dev")

	type brickCase struct {
		name   string
		prefix string
		open   func(t *testing.T) reference.Store
	}
	bricks := []brickCase{
		{
			name:   "mem-custom-prefix",
			prefix: "tenants/acme",
			open: func(t *testing.T) reference.Store {
				s, err := refmem.New(object.SHA1, refmem.DefaultOptions())
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
		},
		{
			name:   "files-brick-custom-prefix",
			prefix: "tenants/acme",
			open: func(t *testing.T) reference.Store {
				s, err := reffiles.Open(ctx, t.TempDir(), object.SHA1, reffiles.DefaultOptions())
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
		},
		{
			name:   "reftable-brick-custom-prefix",
			prefix: "tenants/acme",
			open: func(t *testing.T) reference.Store {
				s, err := refreftable.Open(ctx, t.TempDir(), object.SHA1, refreftable.DefaultOptions())
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
		},
		{
			name:   "gitdir-files-git-namespace",
			prefix: "refs/namespaces/acme",
			open: func(t *testing.T) reference.Store {
				commonDir, _, _ := initGitdirLayout(t, gitdir.RefBackendFiles)
				fOpts := nativeFilesOptions()
				fOpts.Validator = newStrictTestValidator()
				s, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
					Backend: gitdir.RefBackendFiles,
					Files:   fOpts,
				})
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
		},
		{
			name:   "gitdir-reftable-git-namespace",
			prefix: "refs/namespaces/acme",
			open: func(t *testing.T) reference.Store {
				commonDir, _, _ := initGitdirLayout(t, gitdir.RefBackendReftable)
				rOpts := refreftable.DefaultOptions()
				rOpts.Validator = newStrictTestValidator()
				s, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
					Backend:  gitdir.RefBackendReftable,
					Reftable: rOpts,
				})
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
		},
	}

	for _, bc := range bricks {
		t.Run(bc.name, func(t *testing.T) {
			t.Parallel()
			backing := bc.open(t)
			sibPref := strings.Replace(bc.prefix, "acme", "beta", 1)
			copyPref := strings.Replace(bc.prefix, "acme", "gamma", 1)

			strictV := newStrictTestValidator()
			rawTenantA := namespace.Wrap(backing, namespace.MustNewPrefix(bc.prefix))
			tenantA := reference.WrapValidator(rawTenantA, strictV)
			tenantB := reference.WrapValidator(
				namespace.Wrap(backing, namespace.MustNewPrefix(sibPref)),
				strictV,
			)
			tenantC := reference.WrapValidator(
				namespace.Wrap(backing, namespace.MustNewPrefix(copyPref)),
				strictV,
			)

			if err := reflog.Apply(ctx, tenantA,
				reflog.BatchUpdate{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
				reflog.BatchUpdate{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(idA1), Log: opt.Of(reflog.Input{Committer: sampleIdent(100), Message: "init a"})},
			); err != nil {
				t.Fatalf("tenantA initial Apply: %v", err)
			}
			if err := reflog.Apply(ctx, tenantB,
				reflog.BatchUpdate{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
				reflog.BatchUpdate{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(idB1), Log: opt.Of(reflog.Input{Committer: sampleIdent(101), Message: "init b"})},
			); err != nil {
				t.Fatalf("tenantB initial Apply: %v", err)
			}

			// Dereferencing update through HEAD with TrackedSymref = HEAD updates refs/heads/main
			// and dual-logs inside tenant A without touching tenant B.
			hsA, ok := reference.UnwrapAs[reflog.Store](tenantA)
			if !ok {
				t.Fatalf("reflog.Store missing on tenantA")
			}
			if _, err := hsA.UpdateWithLog(ctx, reflog.Batch{
				TrackedSymref: opt.Of(headRef),
				Updates: []reflog.BatchUpdate{{
					Name: headRef,
					Old:  reference.ExpectID(idA1),
					New:  reference.SetDirect(idA2),
					Log:  opt.Of(reflog.Input{Committer: sampleIdent(102), Message: "commit a2"}),
				}},
			}); err != nil {
				t.Fatalf("tenantA deref UpdateWithLog: %v", err)
			}

			resB, err := reference.Resolve(ctx, tenantB, headRef)
			if err != nil || resB.ID != idB1 {
				t.Fatalf("Resolve(tenantB, HEAD) = (%+v, %v), want %s", resB, err, idB1)
			}

			// Rename refs/heads/main -> refs/heads/dev with RetargetSymref = HEAD in tenant A.
			if _, err := hsA.TransferHistory(ctx, reflog.TransferRequest{
				Source:         mainRef,
				Destination:    devRef,
				OldSource:      reference.ExpectID(idA2),
				OldDestination: reference.ExpectNoRef(),
				Committer:      sampleIdent(103),
				Message:        "Branch: renamed refs/heads/main to refs/heads/dev",
				RetargetSymref: opt.Of(headRef),
			}); err != nil {
				t.Fatalf("tenantA TransferHistory: %v", err)
			}
			headValA, err := tenantA.Lookup(ctx, headRef)
			if err != nil || !headValA.IsSymbolic() || headValA.Target() != devRef {
				t.Fatalf("tenantA HEAD after rename = (%v, %v), want Symbolic(refs/heads/dev)", headValA, err)
			}

			// NonMemberOperandAdmitter admits non-enumerated "FOO" in tenant coordinates,
			// and RawView inspects raw tenant entries (including out-of-namespace
			// symbolic targets) without leaking sibling tenant names!
			rawHost := reference.RawView(backing)
			if err := reference.Apply(ctx, rawHost, reference.Update{
				Name:    reference.MustNewName(bc.prefix + "/refs/heads/escaped"),
				Old:     reference.ExpectNoRef(),
				New:     reference.SetSymbolic(reference.MustNewName(sibPref + "/refs/heads/main")),
				NoDeref: true,
			}); err != nil {
				t.Fatalf("seed escaped symref on rawHost: %v", err)
			}
			nativeA := reference.WrapValidator(rawTenantA, newNonMemberUpdateTestValidator())
			var heldLocksA []string
			if _, err := nativeA.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name: reference.MustNewName("FOO"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(idA1),
				}},
				Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
					if ev.Phase == reference.PhasePrepared {
						heldLocksA = slices.Clone(ev.HeldLocks)
					}
					return nil
				}),
			}); err != nil {
				t.Fatalf("nativeA Update(FOO): %v", err)
			}
			for _, hl := range heldLocksA {
				if strings.Contains(hl, bc.prefix) {
					t.Fatalf("TransactionEvent.HeldLocks leaked namespace prefix %q: %v", bc.prefix, heldLocksA)
				}
			}
			var rawExamined []string
			if err := reference.RawView(tenantA).Each(ctx, "", func(r reference.Ref) error {
				rawExamined = append(rawExamined, r.Name)
				return nil
			}); err != nil {
				t.Fatalf("RawView(tenantA).Each: %v", err)
			}
			if !slices.Contains(rawExamined, "FOO") || !slices.Contains(rawExamined, "HEAD") || !slices.Contains(rawExamined, "refs/heads/escaped") {
				t.Fatalf("RawView(tenantA) names = %v, want FOO, HEAD, refs/heads/escaped", rawExamined)
			}
			for _, ex := range rawExamined {
				if strings.Contains(ex, "beta") {
					t.Fatalf("RawView(tenantA) leaked sibling tenant entry %q: %v", ex, rawExamined)
				}
			}
			// Clean up FOO and escaped via nativeA before migrating under strict validator.
			if err := reference.Apply(ctx, nativeA,
				reference.Update{Name: reference.MustNewName("FOO"), Old: reference.ExpectID(idA1), New: reference.Delete()},
				reference.Update{Name: reference.MustNewName("refs/heads/escaped"), Old: reference.ExpectAny(), New: reference.Delete()},
			); err != nil {
				t.Fatalf("nativeA Delete(FOO, escaped): %v", err)
			}

			// Cross-tenant Migrate(tenantA -> tenantC) on the SAME backing store succeeds.
			if err := reflog.Migrate(ctx, tenantA, tenantC, reflog.MigrateOptions{}); err != nil {
				t.Fatalf("Migrate(tenantA -> tenantC): %v", err)
			}
			resC, err := reference.Resolve(ctx, tenantC, headRef)
			if err != nil || resC.Name != devRef || resC.ID != idA2 {
				t.Fatalf("Resolve(tenantC, HEAD) after Migrate = (%+v, %v)", resC, err)
			}
		})
	}

	// Linked-worktree namespace overlap check: Migrate between wt1 and wt2 wrapped
	// in the SAME shared namespace is refused, whereas disjoint namespaces succeed!
	commonDir, wt1Dir, wt2Dir := initGitdirLayout(t, gitdir.RefBackendFiles)
	mainGD, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
		Backend: gitdir.RefBackendFiles,
		Files:   nativeFilesOptions(),
	})
	if err != nil {
		t.Fatal(err)
	}
	wt1, err := mainGD.OpenWorktree(ctx, wt1Dir, "wt1")
	if err != nil {
		t.Fatal(err)
	}
	wt2, err := mainGD.OpenWorktree(ctx, wt2Dir, "wt2")
	if err != nil {
		t.Fatal(err)
	}
	nsWT1Same := namespace.Wrap(wt1, namespace.MustNewPrefix("refs/namespaces/shared-ns"))
	nsWT2Same := namespace.Wrap(wt2, namespace.MustNewPrefix("refs/namespaces/shared-ns"))
	nsWT1Parent := namespace.Wrap(wt1, namespace.MustNewPrefix("refs/namespaces"))
	if err := reflog.Migrate(ctx, nsWT1Same, nsWT2Same, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate across worktrees on same shared namespace = %v, want ErrMigrationRefused", err)
	}
	if err := reflog.Migrate(ctx, mainGD, nsWT2Same, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate from unnamespaced root to shared namespace = %v, want ErrMigrationRefused", err)
	}
	if err := reflog.Migrate(ctx, nsWT1Parent, nsWT2Same, reflog.MigrateOptions{}); !errors.Is(err, reference.ErrMigrationRefused) {
		t.Fatalf("Migrate from parent namespace to child namespace = %v, want ErrMigrationRefused", err)
	}
	if err := reference.Apply(ctx, nsWT1Same, reference.Update{
		Name: mainRef,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(idA1),
	}); err != nil {
		t.Fatal(err)
	}
	nsWT2Other := namespace.Wrap(wt2, namespace.MustNewPrefix("refs/namespaces/other-ns"))
	if err := reflog.Migrate(ctx, nsWT1Same, nsWT2Other, reflog.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate across worktrees on disjoint shared namespaces = %v, want nil", err)
	}
}

func TestCapabilityTruthfulnessAcrossBackends(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	assertCaps := func(
		t *testing.T,
		label string,
		s reference.Store,
		wantLog bool,
		wantIndex bool,
		wantExtraRoots bool,
	) {
		t.Helper()
		if _, ok := reference.UnwrapAs[reflog.Store](s); ok != wantLog {
			t.Fatalf("%s UnwrapAs[reflog.Store] = %v, want %v", label, ok, wantLog)
		}
		if _, ok := reference.UnwrapAs[reflog.PropertyReporter](s); ok != wantLog {
			t.Fatalf("%s UnwrapAs[reflog.PropertyReporter] = %v, want %v", label, ok, wantLog)
		}
		if _, ok := reference.UnwrapAs[reference.ObjectIndexReader](s); ok != wantIndex {
			t.Fatalf("%s UnwrapAs[reference.ObjectIndexReader] = %v, want %v", label, ok, wantIndex)
		}
		if _, ok := reference.UnwrapAs[reference.ExtraRootSource](s); ok != wantExtraRoots {
			t.Fatalf("%s UnwrapAs[reference.ExtraRootSource] = %v, want %v", label, ok, wantExtraRoots)
		}
		if _, ok := reference.UnwrapAs[partition.PhysicalViewProvider](s); !ok {
			t.Fatalf("%s missing partition.PhysicalViewProvider", label)
		}
		if _, ok := reference.UnwrapAs[reference.PeeledScanner](s); !ok {
			t.Fatalf("%s missing reference.PeeledScanner", label)
		}
	}

	// 1. partition.New over refmem.NewPure(object.SHA1) exposes ObjectIndexReader (no reflog.Store, no ExtraRootSource).
	pureCommon, storeErr := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr)
	}
	pureWT, storeErr2 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr2)
	}
	pureMain := partition.New(pureCommon, partition.Options{
		PrivateNames: pattern.Func(gitdir.IsWorktreePrivatePath),
	})
	pureLinked := partition.New(pureCommon, partition.Options{
		Private:      pureWT,
		PrivateNames: pattern.Func(gitdir.IsWorktreePrivatePath),
	})
	assertCaps(t, "pureMain", pureMain, false, true, false)
	assertCaps(t, "pureLinked", pureLinked, false, true, false)
	if spec := pureMain.PhysicalViewSpec(); spec.Private != nil || spec.Shared != pureCommon {
		t.Fatalf("pureMain.PhysicalViewSpec() = %+v, want Shared=pureCommon", spec)
	}
	if spec := pureLinked.PhysicalViewSpec(); spec.Private != pureWT || spec.Shared != pureCommon {
		t.Fatalf("pureLinked.PhysicalViewSpec() = %+v, want Private=pureWT Shared=pureCommon", spec)
	}

	// 2. BackendReftable exposes reflog, ObjectIndexReader, and PhysicalViewProvider, but NOT ExtraRootSource.
	rtCommon, rtWT1, _ := initGitdirLayout(t, gitdir.RefBackendReftable)
	rtMain, err := gitdir.OpenReferences(ctx, rtCommon, object.SHA1, gitdir.ReferenceOptions{
		Backend:  gitdir.RefBackendReftable,
		Reftable: refreftable.DefaultOptions(),
	})
	if err != nil {
		t.Fatal(err)
	}
	rtWT, err := rtMain.OpenWorktree(ctx, rtWT1, "wt1")
	if err != nil {
		t.Fatal(err)
	}
	assertCaps(t, "reftableMain", rtMain, true, true, false)
	assertCaps(t, "reftableWT", rtWT, true, true, false)
	if rtSpec := rtWT.PhysicalViewSpec(); rtSpec.Private == nil || rtSpec.Shared == nil ||
		rtSpec.PrivateStackLabel != "worktrees/wt1/reftable" || rtSpec.SharedUnexamined != "reftable/<merged-refs>" ||
		rtSpec.QualifyPrivate("HEAD") != "worktrees/wt1/HEAD" {
		t.Fatalf("rtWT.PhysicalViewSpec() = %+v", rtSpec)
	}

	// 3. BackendFiles exposes reflog, ObjectIndexReader, ExtraRootSource, and PhysicalViewProvider.
	filesCommon, filesWT1, _ := initGitdirLayout(t, gitdir.RefBackendFiles)
	filesMain, err := gitdir.OpenReferences(ctx, filesCommon, object.SHA1, gitdir.ReferenceOptions{
		Backend: gitdir.RefBackendFiles,
		Files:   nativeFilesOptions(),
	})
	if err != nil {
		t.Fatal(err)
	}
	filesWT, err := filesMain.OpenWorktree(ctx, filesWT1, "wt1")
	if err != nil {
		t.Fatal(err)
	}
	assertCaps(t, "filesMain", filesMain, true, true, true)
	assertCaps(t, "filesWT", filesWT, true, true, true)
	if fSpec := filesWT.PhysicalViewSpec(); fSpec.Private == nil || fSpec.Shared == nil ||
		fSpec.SharedUnexamined != "<common>" || fSpec.QualifyPrivate("HEAD") != "worktrees/wt1/HEAD" {
		t.Fatalf("filesWT.PhysicalViewSpec() = %+v", fSpec)
	}
}

func TestZeroOptionBackendSymmetryAndStructuralMetadataBlocking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := sampleID(object.SHA1, 0x91)
	id2 := sampleID(object.SHA1, 0x92)

	collectNames := func(t *testing.T, s reference.Store) []string {
		t.Helper()
		var out []string
		if err := s.Each(ctx, "", func(r reference.Ref) error {
			out = append(out, r.Name)
			return nil
		}); err != nil {
			t.Fatalf("Each: %v", err)
		}
		return out
	}

	var filesMainNames, reftableMainNames, filesWTNames, reftableWTNames []string
	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		commonDir, wt1Dir, _ := initGitdirLayout(t, backend)
		mainStore, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
			Backend: backend,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Zero-option OpenWorktree defaults PrivateNames to gitdir.IsWorktreePrivateName,
		// routing HEAD to wt1Dir while sharing meta/x and refs/heads/main.
		wt1, err := mainStore.OpenWorktree(ctx, wt1Dir, "wt1")
		if err != nil {
			t.Fatal(err)
		}

		metaX := reference.MustNewName("meta/x")
		head := reference.MustNewName("HEAD")
		branch := reference.MustNewName("refs/heads/main")
		if _, err := mustLogStore(t, wt1).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: metaX, New: reference.SetDirect(id1), Log: opt.Of(reflog.Input{Committer: sampleIdent(10), Message: "meta"})},
				{Name: branch, New: reference.SetDirect(id2), Log: opt.Of(reflog.Input{Committer: sampleIdent(11), Message: "main"})},
				{Name: head, NoDeref: true, New: reference.SetSymbolic(branch), Log: opt.Of(reflog.Input{Committer: sampleIdent(12), Message: "head"})},
			},
		}); err != nil {
			t.Fatalf("%s zero-option UpdateWithLog: %v", backend, err)
		}

		for _, view := range []*gitdir.ReferenceStore{mainStore, wt1} {
			val, err := view.Lookup(ctx, metaX)
			if err != nil || val.TargetID() != id1 {
				t.Fatalf("%s Lookup(meta/x) = (%v, %v), want %s", backend, val, err, id1)
			}
		}
		if _, err := mainStore.Lookup(ctx, head); !errors.Is(err, reference.ErrNotExist) {
			t.Fatalf("%s mainStore unexpectedly saw wt1 private HEAD: %v", backend, err)
		}
		if hVal, err := wt1.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != branch {
			t.Fatalf("%s wt1 Lookup(HEAD) = (%v, %v), want Symbolic(%s)", backend, hVal, err, branch)
		}

		gotMain := collectNames(t, mainStore)
		gotWT := collectNames(t, wt1)
		if backend == gitdir.RefBackendFiles {
			filesMainNames = gotMain
			filesWTNames = gotWT
		} else {
			reftableMainNames = gotMain
			reftableWTNames = gotWT
		}
	}
	if !slices.Equal(filesMainNames, reftableMainNames) || !slices.Equal(filesMainNames, []string{"meta/x", "refs/heads/main"}) {
		t.Fatalf("zero-option main symmetry mismatch: files=%v reftable=%v", filesMainNames, reftableMainNames)
	}
	if !slices.Equal(filesWTNames, reftableWTNames) || !slices.Equal(filesWTNames, []string{"HEAD", "meta/x", "refs/heads/main"}) {
		t.Fatalf("zero-option worktree symmetry mismatch: files=%v reftable=%v", filesWTNames, reftableWTNames)
	}

	// Zero-option BackendFiles structural metadata blocking across Lookup, Update, DeleteHistory, Each, WalkPhysical, and RawStore(),
	// plus zero-option SymlinkTargetMatcher == nil and RetainEmptyDir == nil behavior.
	commonDir, wt1Dir, _ := initGitdirLayout(t, gitdir.RefBackendFiles)
	blockedNames := []string{
		"config",
		"index",
		"FETCH_HEAD",
		"MERGE_HEAD",
		"objects/info/packs",
		"hooks/pre-commit",
	}
	for _, root := range []string{commonDir, wt1Dir} {
		for _, rel := range blockedNames {
			full := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("structural-metadata\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	zeroFiles, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
		Backend: gitdir.RefBackendFiles,
	})
	if err != nil {
		t.Fatal(err)
	}
	zeroFilesWT, err := zeroFiles.OpenWorktree(ctx, wt1Dir, "wt1")
	if err != nil {
		t.Fatal(err)
	}

	metaX := reference.MustNewName("meta/x")
	if err := reference.Apply(ctx, zeroFiles, reference.Update{Name: metaX, New: reference.SetDirect(id1)}); err != nil {
		t.Fatal(err)
	}

	for _, view := range []reference.Store{zeroFiles, zeroFilesWT, zeroFiles.RawStore(), zeroFilesWT.RawStore()} {
		for _, blocked := range blockedNames {
			n := reference.MustNewName(blocked)
			if _, err := view.Lookup(ctx, n); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("Lookup(%q) = %v, want ErrInvalidName", blocked, err)
			}
			if _, err := view.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: n, New: reference.SetDirect(id2)}},
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("Update(%q) = %v, want ErrInvalidName", blocked, err)
			}
			if _, err := mustLogStore(t, view).DeleteHistory(ctx, reflog.DeleteRequest{
				Name:      n,
				RemoveAll: true,
				DeleteRef: true,
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("DeleteHistory(%q) = %v, want ErrInvalidName", blocked, err)
			}
		}
		if got := collectNames(t, view); !slices.Equal(got, []string{"meta/x"}) {
			t.Fatalf("Each = %v, want [meta/x]", got)
		}
		spec := mustPhysicalViewProvider(t, view).PhysicalViewSpec()
		var examined []string
		checkInspector := func(st reference.Store, qualify func(string) string) {
			if st == nil {
				return
			}
			fi, ok := reference.UnwrapAs[files.PhysicalInspector](st)
			if !ok {
				t.Fatalf("expected files.PhysicalInspector on %T", st)
			}
			if err := fi.WalkPhysical(ctx, &files.PhysicalVisitor{
				OnExamined: func(relPath string) {
					if qualify != nil {
						relPath = qualify(relPath)
					}
					examined = append(examined, relPath)
				},
			}); err != nil {
				t.Fatalf("WalkPhysical: %v", err)
			}
		}
		checkInspector(spec.Private, spec.QualifyPrivate)
		checkInspector(spec.Shared, nil)
		if !slices.Equal(examined, []string{"meta/x"}) {
			t.Fatalf("WalkPhysical Examined = %v, want [meta/x]", examined)
		}
	}
	for _, rel := range blockedNames {
		raw, err := os.ReadFile(filepath.Join(commonDir, filepath.FromSlash(rel)))
		if err != nil || string(raw) != "structural-metadata\n" {
			t.Fatalf("metadata file %q altered: (%q, %v)", rel, raw, err)
		}
	}

	// Zero-option SymlinkTargetMatcher == nil does NOT treat a dangling "refs/heads/unborn" symlink as a symbolic ref,
	// and zero-option RetainEmptyDir == nil prunes empty refs/heads after deleting its sole loose ref.
	if err := os.Symlink("refs/heads/unborn", filepath.Join(commonDir, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if _, err := zeroFiles.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("zero-option Lookup(symlink HEAD -> refs/heads/unborn) = %v, want ErrNotExist", err)
	}
	tmpBranch := reference.MustNewName("refs/heads/tmp")
	if err := reference.Apply(ctx, zeroFiles, reference.Update{Name: tmpBranch, New: reference.SetDirect(id1)}); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, zeroFiles, reference.Update{Name: tmpBranch, Old: reference.ExpectID(id1), New: reference.Delete()}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(commonDir, "refs", "heads")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("zero-option RetainEmptyDir unexpectedly retained empty refs/heads: %v", err)
	}
	// Structural `.git` recognition marker `<commonDir>/refs` MUST remain a directory (`REQ-repository-directory-signature`).
	if fi, err := os.Stat(filepath.Join(commonDir, "refs")); err != nil || !fi.IsDir() {
		t.Fatalf("structural <commonDir>/refs directory removed after pruning empty refs/heads: fi=%v err=%v", fi, err)
	}
}

func TestRawStoreClearsPoliciesWhilePreservingIgnorePathAndPartitioning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := sampleID(object.SHA1, 0xa1)
	id2 := sampleID(object.SHA1, 0xa2)
	id3 := sampleID(object.SHA1, 0xa3)

	excludeHidden := func(n reference.Name) bool {
		return strings.HasPrefix(n.String(), "refs/hidden/")
	}
	badSyntax := reference.MustNewName("refs/custom/bad..name")
	hiddenRef := reference.MustNewName("refs/hidden/secret")
	nonMember := reference.MustNewName("meta/x")
	privRef := reference.MustNewName("refs/worktree/raw-priv")

	type rawCapableRefStore interface {
		reference.Store
		reference.RawViewProvider
		reference.ValidatorReporter
	}

	for _, mode := range []string{"files", "reftable", "custom"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var mainStore, wt1 rawCapableRefStore
			var commonDir string

			switch mode {
			case "files":
				var wt1Dir string
				commonDir, wt1Dir, _ = initGitdirLayout(t, gitdir.RefBackendFiles)
				if err := os.WriteFile(filepath.Join(commonDir, "config"), []byte("cfg\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				fOpts := nativeFilesOptions()
				fOpts.ExcludeNames = excludeHidden
				fOpts.Validator = newStrictTestValidator()
				gdMain, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
					Backend: gitdir.RefBackendFiles,
					Files:   fOpts,
				})
				if err != nil {
					t.Fatal(err)
				}
				gdWT, err := gdMain.OpenWorktree(ctx, wt1Dir, "wt1")
				if err != nil {
					t.Fatal(err)
				}
				mainStore, wt1 = gdMain, gdWT
			case "reftable":
				var wt1Dir string
				commonDir, wt1Dir, _ = initGitdirLayout(t, gitdir.RefBackendReftable)
				rOpts := refreftable.DefaultOptions()
				rOpts.ExcludeNames = excludeHidden
				rOpts.Validator = newStrictTestValidator()
				gdMain, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
					Backend:  gitdir.RefBackendReftable,
					Reftable: rOpts,
				})
				if err != nil {
					t.Fatal(err)
				}
				gdWT, err := gdMain.OpenWorktree(ctx, wt1Dir, "wt1")
				if err != nil {
					t.Fatal(err)
				}
				mainStore, wt1 = gdMain, gdWT
			case "custom":
				strictV := newStrictTestValidator()
				rawCommonMem, err := refmem.New(object.SHA1, refmem.DefaultOptions())
				if err != nil {
					t.Fatal(err)
				}
				rawWTMem, err := refmem.New(object.SHA1, refmem.DefaultOptions())
				if err != nil {
					t.Fatal(err)
				}
				commonMem := reference.WrapValidator(rawCommonMem, strictV)
				wtMem := reference.WrapValidator(rawWTMem, strictV)
				mainStore = partition.New(commonMem, partition.Options{
					PrivateNames: pattern.Func(gitdir.IsWorktreePrivatePath),
					Validator:    strictV,
				})
				wt1 = partition.New(commonMem, partition.Options{
					Private:      wtMem,
					PrivateNames: pattern.Func(gitdir.IsWorktreePrivatePath),
					Validator:    strictV,
				})
			}

			// Policy-configured wt1 rejects badSyntax (Validator), hiddenRef (ExcludeNames), and nonMember (Validator/MemberFilter).
			if _, err := wt1.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: badSyntax, New: reference.SetDirect(id1)}},
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("wt1 Update(badSyntax) = %v, want ErrInvalidName", err)
			}
			if _, err := wt1.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: nonMember, New: reference.SetDirect(id1)}},
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("wt1 Update(meta/x) = %v, want ErrInvalidName", err)
			}
			if mode != "custom" {
				if _, err := wt1.Update(ctx, reference.Batch{
					Updates: []reference.Update{{Name: hiddenRef, New: reference.SetDirect(id1)}},
				}); !errors.Is(err, reference.ErrInvalidName) {
					t.Fatalf("wt1 Update(hiddenRef) = %v, want ErrInvalidName", err)
				}
			}

			rawMain := mainStore.RawStore()
			rawWT := wt1.RawStore()
			if rawMain.(reference.ValidatorReporter).Validator() != nil || rawWT.(reference.ValidatorReporter).Validator() != nil {
				t.Fatalf("RawStore Validator() not cleared: main=%v wt=%v",
					rawMain.(reference.ValidatorReporter).Validator(),
					rawWT.(reference.ValidatorReporter).Validator())
			}

			// RawStore clears Validator, ExcludeNames, and Files.MemberFilter.
			if err := reference.Apply(ctx, rawWT,
				reference.Update{Name: badSyntax, New: reference.SetDirect(id1)},
				reference.Update{Name: hiddenRef, New: reference.SetDirect(id2)},
				reference.Update{Name: nonMember, New: reference.SetDirect(id3)},
				reference.Update{Name: privRef, New: reference.SetDirect(id1)},
			); err != nil {
				t.Fatalf("rawWT Apply: %v", err)
			}

			// Policy-configured wt1 STILL hides hiddenRef via ExcludeNames and meta/x via MemberFilter!
			if mode != "custom" {
				if _, err := wt1.Lookup(ctx, hiddenRef); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("wt1 Lookup(hiddenRef) after raw write = %v, want ErrNotExist", err)
				}
			}
			if mode == "files" {
				if _, err := wt1.Lookup(ctx, nonMember); !errors.Is(err, reference.ErrInvalidName) {
					t.Fatalf("wt1 Lookup(meta/x) with MemberFilter = %v, want ErrInvalidName", err)
				}
				// Structural .git IgnorePath remains enforced even on RawStore()!
				for _, meta := range []string{"config", "index", "FETCH_HEAD", "MERGE_HEAD", "objects/info/packs", "hooks/pre-commit"} {
					if _, err := rawWT.Lookup(ctx, reference.MustNewName(meta)); !errors.Is(err, reference.ErrInvalidName) {
						t.Fatalf("rawWT Lookup(%q) = %v, want ErrInvalidName", meta, err)
					}
					if _, err := rawMain.Update(ctx, reference.Batch{
						Updates: []reference.Update{{Name: reference.MustNewName(meta), New: reference.SetDirect(id1)}},
					}); !errors.Is(err, reference.ErrInvalidName) {
						t.Fatalf("rawMain Update(%q) = %v, want ErrInvalidName", meta, err)
					}
				}
			}

			// PrivateNames partitioning remains enforced on RawStore():
			// rawMain sees shared badSyntax, hiddenRef, and meta/x, but NOT wt1's private refs/worktree/raw-priv!
			for _, sharedName := range []reference.Name{badSyntax, hiddenRef, nonMember} {
				if _, err := rawMain.Lookup(ctx, sharedName); err != nil {
					t.Fatalf("rawMain.Lookup(%s) = %v, want shared ref visible", sharedName, err)
				}
			}
			if _, err := rawMain.Lookup(ctx, privRef); !errors.Is(err, reference.ErrNotExist) {
				t.Fatalf("rawMain leaked wt1 private ref %s: %v", privRef, err)
			}
			if v, err := rawWT.Lookup(ctx, privRef); err != nil || v.TargetID() != id1 {
				t.Fatalf("rawWT.Lookup(%s) = (%v, %v), want %s", privRef, v, err, id1)
			}
		})
	}
}

func TestDefaultPrivateNamesEachPeeledAndCustomStoreCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := sampleID(object.SHA1, 0x31)
	id2 := sampleID(object.SHA1, 0x32)
	id3 := sampleID(object.SHA1, 0x33)

	// DefaultOptions sets BackendFiles, Files.EnablePackedRefs=true, and non-zero lock timeouts.
	defOpts := gitdir.DefaultReferenceOptions()
	if defOpts.Backend != gitdir.RefBackendFiles || !defOpts.Files.EnablePackedRefs || defOpts.Files.LooseLockTimeout <= 0 || defOpts.Reftable.LockTimeout <= 0 {
		t.Fatalf("DefaultOptions() = %+v", defOpts)
	}

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		t.Run("default-private-names-and-each-peeled/"+backend.String(), func(t *testing.T) {
			t.Parallel()
			commonDir, wt1Dir, wt2Dir := initGitdirLayout(t, backend)

			opts := gitdir.DefaultReferenceOptions()
			opts.Backend = backend
			mainStore, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, opts)
			if err != nil {
				t.Fatal(err)
			}
			wtViaMethod, err := mainStore.OpenWorktree(ctx, wt1Dir, "wt1")
			if err != nil {
				t.Fatal(err)
			}
			openWTOpts := opts
			openWTOpts.WorktreeDir = wt2Dir
			openWTOpts.WorktreeID = "wt2"
			wtViaOpen, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, openWTOpts)
			if err != nil {
				t.Fatal(err)
			}

			for _, wt := range []*gitdir.ReferenceStore{wtViaMethod, wtViaOpen} {
				if backend == gitdir.RefBackendFiles {
					privF, sharedF := wt.FilesStores()
					if privF == nil || sharedF == nil {
						t.Fatalf("default linked FilesStores() = (%v, %v), want both non-nil", privF, sharedF)
					}
					if _, err := privF.PackRefs(ctx, reffiles.PackOptions{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
						t.Fatalf("linked private store PackRefs = %v, want ErrCapabilityUnavailable", err)
					}
					if _, err := privF.MeasurePackRefs(ctx, reffiles.MeasurePackOptions{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
						t.Fatalf("linked private store MeasurePackRefs = %v, want ErrCapabilityUnavailable", err)
					}
				} else {
					privR, sharedR := wt.ReftableStores()
					if privR == nil || sharedR == nil {
						t.Fatalf("default linked ReftableStores() = (%v, %v), want both non-nil", privR, sharedR)
					}
				}
				privP, sharedP := wt.Partitions()
				if privP == nil || sharedP == nil {
					t.Fatalf("default linked Partitions() = (%v, %v), want both non-nil", privP, sharedP)
				}
				if wt.StoreIdentity() == mainStore.StoreIdentity() {
					t.Fatalf("linked StoreIdentity() = %v, unexpectedly matched mainStore", wt.StoreIdentity())
				}
			}

			// Verify PrivateNames == nil enforces gitdir.IsWorktreePrivateName and EachPeeled merges private + peeled shared tags!
			mainBranch := reference.MustNewName("refs/heads/main")
			tagName := reference.MustNewName("refs/tags/v1.0")
			wtPriv := reference.MustNewName("refs/worktree/item")
			if err := reference.Apply(ctx, mainStore,
				reference.Update{Name: mainBranch, New: reference.SetDirect(id1)},
				reference.Update{Name: wtPriv, New: reference.SetDirect(id1)},
			); err != nil {
				t.Fatal(err)
			}
			if backend == gitdir.RefBackendFiles {
				packedContent := "# pack-refs with: peeled fully-peeled sorted \n" +
					id1.String() + " refs/heads/main\n" +
					id2.String() + " refs/tags/v1.0\n" +
					"^" + id3.String() + "\n" +
					id1.String() + " refs/worktree/packed-priv\n"
				if err := os.WriteFile(filepath.Join(commonDir, "packed-refs"), []byte(packedContent), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := wtViaMethod.Lookup(ctx, reference.MustNewName("refs/worktree/packed-priv")); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("linked worktree leaked packed private ref under default PrivateNames: %v", err)
				}
				wtStrayPacked := "# pack-refs with: peeled fully-peeled sorted \n" +
					id1.String() + " refs/worktree/stray-local-packed\n"
				for _, wtDir := range []string{wt1Dir, wt2Dir} {
					if err := os.WriteFile(filepath.Join(wtDir, "packed-refs"), []byte(wtStrayPacked), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				for _, wt := range []*gitdir.ReferenceStore{wtViaMethod, wtViaOpen} {
					if _, err := wt.Lookup(ctx, reference.MustNewName("refs/worktree/stray-local-packed")); !errors.Is(err, reference.ErrNotExist) {
						t.Fatalf("linked worktree read stray per-worktree packed-refs: %v", err)
					}
				}
			} else {
				peeledVal, err := reference.NewDirectPeeled(id2, id3)
				if err != nil {
					t.Fatal(err)
				}
				if err := reference.Apply(ctx, mainStore,
					reference.Update{Name: tagName, New: reference.SetValue(peeledVal)},
				); err != nil {
					t.Fatal(err)
				}
			}
			if err := reference.Apply(ctx, wtViaMethod,
				reference.Update{Name: reference.MustNewName("HEAD"), NoDeref: true, New: reference.SetSymbolic(mainBranch)},
				reference.Update{Name: wtPriv, New: reference.SetDirect(id2)},
			); err != nil {
				t.Fatal(err)
			}

			wtPeeledScanner, hasPeeled := reference.UnwrapAs[reference.PeeledScanner](wtViaMethod)
			if !hasPeeled {
				t.Fatalf("expected PeeledScanner on %s linked worktree store", backend)
			}
			var peeledRefs []reference.Ref
			if err := wtPeeledScanner.EachPeeled(ctx, "", func(r reference.Ref) error {
				peeledRefs = append(peeledRefs, r)
				return nil
			}); err != nil {
				t.Fatalf("EachPeeled: %v", err)
			}
			var gotNames []string
			var gotTagPeeled object.ID
			var hasTagPeeled bool
			for _, r := range peeledRefs {
				gotNames = append(gotNames, r.Name)
				if r.Name == "refs/tags/v1.0" {
					gotTagPeeled, hasTagPeeled = r.Value.PeeledID()
				}
			}
			if !slices.Equal(gotNames, []string{"HEAD", "refs/heads/main", "refs/tags/v1.0", "refs/worktree/item"}) {
				t.Fatalf("EachPeeled names = %v", gotNames)
			}
			if !hasTagPeeled || gotTagPeeled != id3 {
				t.Fatalf("EachPeeled refs/tags/v1.0 PeeledID = (%s, %v), want (%s, true)", gotTagPeeled, hasTagPeeled, id3)
			}

			// Custom PrivateNames override is honored cleanly (e.g. sharing all names when returning false).
			shareAllOpts := opts
			shareAllOpts.WorktreeDir = wt1Dir
			shareAllOpts.WorktreeID = "wt1"
			shareAllOpts.PrivateNames = func(reference.Name) bool { return false }
			wtShareAll, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, shareAllOpts)
			if err != nil {
				t.Fatal(err)
			}
			if v, err := wtShareAll.Lookup(ctx, wtPriv); err != nil || v.TargetID() != id1 {
				t.Fatalf("custom PrivateNames override Lookup(wtPriv) = (%v, %v), want shared %s", v, err, id1)
			}
		})
	}

	t.Run("WrapValidator and minimal custom partition.Store without PropertyReporter or PeeledScanner", func(t *testing.T) {
		t.Parallel()
		minStore := &minimalCustomStore{
			format: object.SHA1,
			refs: map[string]reference.Value{
				"refs/heads/bad..name": reference.SetDirect(id1).Value(),
				"refs/heads/main":      reference.SetDirect(id2).Value(),
			},
		}
		gd := partition.New(minStore, partition.Options{})
		// Truthful capability reporting: a minimal custom store without PropertyReporter or PeeledScanner
		// must NOT spoof either capability through gitdir.Store or WrapValidator.
		if props, ok := reference.PropertiesOf(gd); ok {
			t.Fatalf("minimal custom store PropertiesOf(gd) = (%+v, true), want (_, false)", props)
		}
		if _, ok := reference.UnwrapAs[reference.PropertyReporter](gd); ok {
			t.Fatalf("minimal custom store unexpectedly exposed PropertyReporter on gd")
		}
		if _, ok := reference.UnwrapAs[reference.PeeledScanner](gd); ok {
			t.Fatalf("minimal custom store unexpectedly exposed PeeledScanner on gd")
		}
		wrapped := reference.WrapValidator(gd, newStrictTestValidator())
		if _, ok := reference.PropertiesOf(wrapped); ok {
			t.Fatalf("minimal custom store unexpectedly exposed PropertyReporter on wrapped")
		}
		if _, ok := reference.UnwrapAs[reference.PeeledScanner](wrapped); ok {
			t.Fatalf("minimal custom store unexpectedly exposed PeeledScanner on wrapped")
		}
		if _, err := wrapped.Lookup(ctx, reference.MustNewName("refs/heads/bad..name")); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("wrapped.Lookup(bad) = %v, want ErrInvalidName", err)
		}
		if _, err := wrapped.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/bad..name"), New: reference.SetDirect(id1)}},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("wrapped.Update(bad) = %v, want ErrInvalidName", err)
		}
		// Each projects invalid stored names as Broken on minimal non-PeeledScanner custom stores,
		// while built-in files/reftable gitdir stores expose PeeledScanner via InterceptedCapabilities.
		var brokenEach bool
		if err := wrapped.Each(ctx, "", func(r reference.Ref) error {
			if r.Name == "refs/heads/bad..name" {
				brokenEach = r.Broken
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !brokenEach {
			t.Fatalf("expected Broken projection in Each (%v)", brokenEach)
		}
		fOpts := gitdir.DefaultReferenceOptions()
		filesGD, err := gitdir.OpenReferences(ctx, t.TempDir(), object.SHA1, fOpts)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := reference.PropertiesOf(filesGD); !ok {
			t.Fatalf("expected built-in files gitdir store to expose PropertyReporter")
		}
		if _, ok := reference.UnwrapAs[reference.PeeledScanner](filesGD); !ok {
			t.Fatalf("expected built-in files gitdir store to expose PeeledScanner")
		}
	})
}

type minimalCustomStore struct {
	format object.Format
	refs   map[string]reference.Value
}

func (s *minimalCustomStore) Format() object.Format { return s.format }

func (s *minimalCustomStore) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	v, ok := s.refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

func (s *minimalCustomStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	keys := make([]string, 0, len(s.refs))
	for k := range s.refs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(reference.Ref{Name: k, Value: s.refs[k]}); err != nil {
			return err
		}
	}
	return nil
}

func (s *minimalCustomStore) Update(_ context.Context, _ reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}

func TestCompanionPIDForwardedAcrossBackendsAndWorktrees(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		t.Run(backend.String(), func(t *testing.T) {
			t.Parallel()
			commonDir, wtDir, _ := initGitdirLayout(t, backend)
			fOpts := nativeFilesOptions()
			fOpts.CompanionPID = 7654
			rOpts := refreftable.DefaultOptions()
			rOpts.CompanionPID = 7654
			mainStore, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				Backend:  backend,
				Files:    fOpts,
				Reftable: rOpts,
			})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			wtStore, err := mainStore.OpenWorktree(ctx, wtDir, "wt1")
			if err != nil {
				t.Fatalf("OpenWorktree: %v", err)
			}

			var expectedPIDPath string
			if backend == gitdir.RefBackendFiles {
				expectedPIDPath = filepath.Join(wtDir, "HEAD~pid.lock")
			} else {
				expectedPIDPath = filepath.Join(wtDir, "reftable", "tables.list~pid.lock")
			}

			var sawPID string
			_, err = wtStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name:    reference.RawName("HEAD"),
					NoDeref: true,
					New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
				}},
				Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
					if ev.Phase == reference.PhasePrepared {
						raw, rErr := os.ReadFile(expectedPIDPath)
						if rErr == nil {
							sawPID = string(raw)
						}
					}
					return nil
				}),
			})
			if err != nil {
				t.Fatalf("wtStore.Update(HEAD): %v", err)
			}
			if sawPID != "pid 7654\n" {
				t.Fatalf("worktree companion ~pid.lock = %q, want %q", sawPID, "pid 7654\n")
			}
			if _, stErr := os.Lstat(expectedPIDPath); !errors.Is(stErr, os.ErrNotExist) {
				t.Fatalf("companion ~pid.lock survived commit: %v", stErr)
			}
		})
	}
}

func TestGitdirStoreIdentityAndRegionsSelfMigrationRefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	head := reference.MustNewName("HEAD")
	mainBranch := reference.MustNewName("refs/heads/main")
	id1 := sampleID(object.SHA1, 0x81)
	id2 := sampleID(object.SHA1, 0x82)

	// Unsafe files-layout TrackedSymref / RetargetSymref on BackendFiles fails
	// with ErrInvalidName ahead of context cancellation (REQ-reference-invalid-first).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	unsafeSym := reference.RawName("../escape")
	for _, tc := range []struct {
		name string
		opts gitdir.ReferenceOptions
	}{
		{
			name: "TrackedSymref",
			opts: gitdir.ReferenceOptions{
				Backend: gitdir.RefBackendFiles,
				Files: reffiles.Options{
					TrackedSymref: unsafeSym,
				},
			},
		},
		{
			name: "RetargetSymref",
			opts: gitdir.ReferenceOptions{
				Backend: gitdir.RefBackendFiles,
				Files: reffiles.Options{
					RetargetSymref: unsafeSym,
				},
			},
		},
	} {
		var invErr *reference.InvalidNameError
		_, oErr := gitdir.OpenReferences(canceledCtx, filepath.Join(t.TempDir(), "missing"), object.SHA1, tc.opts)
		if !errors.Is(oErr, reference.ErrInvalidName) || !errors.As(oErr, &invErr) {
			t.Fatalf("Open(%s=../escape, cancelled) = %v, want *reference.InvalidNameError", tc.name, oErr)
		}
	}

	// Open-time canonical CommonDir pins StoreIdentity so symlink retargeting
	// never causes StoreIdentity drift across BindValidator/RawStore.
	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		symBase := t.TempDir()
		realCommon := filepath.Join(symBase, "real-common")
		otherCommon := filepath.Join(symBase, "other-common")
		linkCommon := filepath.Join(symBase, "link-common")
		for _, d := range []string{realCommon, otherCommon} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
			if backend == gitdir.RefBackendReftable {
				if err := os.MkdirAll(filepath.Join(d, "reftable"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := os.Symlink(realCommon, linkCommon); err != nil {
			t.Fatal(err)
		}
		pinnedGD, err := gitdir.OpenReferences(ctx, linkCommon, object.SHA1, gitdir.ReferenceOptions{
			Backend: backend,
		})
		if err != nil {
			t.Fatal(err)
		}
		idBefore := pinnedGD.StoreIdentity()
		_ = os.Remove(linkCommon)
		if err := os.Symlink(otherCommon, linkCommon); err != nil {
			t.Fatal(err)
		}
		if got := pinnedGD.BindValidator(newStrictTestValidator()).StoreIdentity(); got != idBefore {
			t.Fatalf("%s StoreIdentity drifted after symlink retarget: got %#v, want %#v", backend, got, idBefore)
		}
	}

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		t.Run(backend.String(), func(t *testing.T) {
			t.Parallel()
			commonDir, wt1Dir, _ := initGitdirLayout(t, backend)
			symBase := t.TempDir()
			symCommon := filepath.Join(symBase, "sym-common")
			symWT1 := filepath.Join(symBase, "sym-wt1")
			if err := os.Symlink(commonDir, symCommon); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(wt1Dir, symWT1); err != nil {
				t.Fatal(err)
			}

			gd1, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				Backend:  backend,
				Files:    nativeFilesOptions(),
				Reftable: refreftable.DefaultOptions(),
			})
			if err != nil {
				t.Fatal(err)
			}
			gd2, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				Backend:  backend,
				Files:    nativeFilesOptions(),
				Reftable: refreftable.DefaultOptions(),
			})
			if err != nil {
				t.Fatal(err)
			}
			gdSym, err := gitdir.OpenReferences(ctx, symCommon, object.SHA1, gitdir.ReferenceOptions{
				Backend:  backend,
				Files:    nativeFilesOptions(),
				Reftable: refreftable.DefaultOptions(),
			})
			if err != nil {
				t.Fatal(err)
			}
			wtSub, err := gd1.OpenWorktree(ctx, wt1Dir, "wt1")
			if err != nil {
				t.Fatal(err)
			}
			wtIndep, err := gitdir.OpenReferences(ctx, symCommon, object.SHA1, gitdir.ReferenceOptions{
				WorktreeDir: symWT1,
				Backend:     backend,
				Files:       nativeFilesOptions(),
				Reftable:    refreftable.DefaultOptions(),
			})
			if err != nil {
				t.Fatal(err)
			}

			var sharedBrick, indepSharedBrick, indepPartMain, indepPartWT reference.Store
			if backend == gitdir.RefBackendFiles {
				_, sb := gd1.FilesStores()
				sharedBrick = sb
				indep, oErr := reffiles.Open(ctx, symCommon, object.SHA1, reffiles.DefaultOptions())
				if oErr != nil {
					t.Fatal(oErr)
				}
				indepSharedBrick = indep
				pm, oErr := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
					SharedDir:    symCommon,
					Format:       object.SHA1,
					Files:        nativeFilesOptions(),
					PrivateNames: gitdir.IsWorktreePrivateName,
				})
				if oErr != nil {
					t.Fatal(oErr)
				}
				indepPartMain = pm
				pw, oErr := reffiles.OpenPeer(ctx, pm, reffiles.PeerOptions{PrivateDir: symWT1})
				if oErr != nil {
					t.Fatal(oErr)
				}
				indepPartWT = pw
			} else {
				_, sb := gd1.ReftableStores()
				sharedBrick = sb
				indep, oErr := refreftable.Open(ctx, filepath.Join(symCommon, "reftable"), object.SHA1, refreftable.DefaultOptions())
				if oErr != nil {
					t.Fatal(oErr)
				}
				indepSharedBrick = indep
				pm, oErr := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
					SharedStackDir: filepath.Join(symCommon, "reftable"),
					Format:         object.SHA1,
					Reftable:       refreftable.DefaultOptions(),
					PrivateNames:   gitdir.IsWorktreePrivateName,
				})
				if oErr != nil {
					t.Fatal(oErr)
				}
				indepPartMain = pm
				pw, oErr := refreftable.OpenPeer(ctx, pm, refreftable.PeerOptions{PrivateStackDir: filepath.Join(symWT1, "reftable")})
				if oErr != nil {
					t.Fatal(oErr)
				}
				indepPartWT = pw
			}

			// Seed 0 live references and 1 HEAD reflog entry so unrefused self-migration
			// would otherwise succeed (0 live updates) and duplicate or republish HEAD's log.
			if err := mustLogStore(t, gd1).AppendHistory(ctx, reflog.AppendRequest{
				Name:      head,
				OldID:     reference.NullID(object.SHA1),
				NewID:     id1,
				Committer: sampleIdent(10),
				Message:   "orphan-head-log",
			}); err != nil {
				t.Fatal(err)
			}

			var beforeList []byte
			if backend == gitdir.RefBackendReftable {
				var rErr error
				beforeList, rErr = os.ReadFile(filepath.Join(commonDir, "reftable", "tables.list"))
				if rErr != nil {
					t.Fatal(rErr)
				}
			}

			for _, tc := range []struct {
				name string
				src  reference.Store
				dst  reference.Store
			}{
				{name: "duplicate-gitdir", src: gd1, dst: gd2},
				{name: "symlink-gitdir", src: gd1, dst: gdSym},
				{name: "gitdir-to-open-partition-main", src: gd1, dst: indepPartMain},
				{name: "worktree-to-open-partition-peer", src: wtSub, dst: indepPartWT},
				{name: "gitdir-to-unwrapped-shared-brick", src: gd1, dst: sharedBrick},
				{name: "gitdir-to-indep-shared-brick", src: gd1, dst: indepSharedBrick},
				{name: "main-to-open-worktree", src: gd1, dst: wtSub},
				{name: "main-to-indep-symlink-worktree", src: gd1, dst: wtIndep},
			} {
				t.Run(tc.name, func(t *testing.T) {
					mErr := reflog.Migrate(ctx, tc.src, tc.dst, reflog.MigrateOptions{})
					if !errors.Is(mErr, reference.ErrMigrationRefused) {
						t.Fatalf("Migrate(%s) err = %v, want ErrMigrationRefused", tc.name, mErr)
					}
					if backend == gitdir.RefBackendFiles {
						rawLog, rErr := os.ReadFile(filepath.Join(commonDir, "logs", "HEAD"))
						if rErr != nil {
							t.Fatalf("ReadFile(logs/HEAD) after %s: %v", tc.name, rErr)
						}
						entries, pErr := reflog.ParseLog(object.SHA1, "HEAD", rawLog)
						if pErr != nil || len(entries) != 1 {
							t.Fatalf("ParseLog(logs/HEAD) after %s = (%+v, %v), want 1 entry", tc.name, entries, pErr)
						}
					} else {
						afterList, rErr := os.ReadFile(filepath.Join(commonDir, "reftable", "tables.list"))
						if rErr != nil {
							t.Fatal(rErr)
						}
						if !bytes.Equal(beforeList, afterList) {
							t.Fatalf("tables.list mutated after %s:\nbefore: %q\nafter:  %q", tc.name, beforeList, afterList)
						}
						hist, hErr := mustLogStore(t, gd1).History(ctx, head)
						if hErr != nil || len(hist) != 1 {
							t.Fatalf("History(HEAD) after %s = (%+v, %v), want 1 entry", tc.name, hist, hErr)
						}
					}
				})
			}
		})
	}

	t.Run("same-repo-files-to-reftable-succeeds", func(t *testing.T) {
		t.Parallel()
		repoGitDir := filepath.Join(t.TempDir(), ".git")
		for _, sub := range []string{"refs/heads", "logs/refs/heads", "reftable"} {
			if err := os.MkdirAll(filepath.Join(repoGitDir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		fOpts := nativeFilesOptions()
		fOpts.TrackedSymref = head
		gdFiles, err := gitdir.OpenReferences(ctx, repoGitDir, object.SHA1, gitdir.ReferenceOptions{
			Backend: gitdir.RefBackendFiles,
			Files:   fOpts,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mustLogStore(t, gdFiles).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{
					Name:    head,
					New:     reference.SetSymbolic(mainBranch),
					NoDeref: true,
				},
				{
					Name: mainBranch,
					New:  reference.SetDirect(id1),
					Log:  opt.Of(reflog.Input{Committer: sampleIdent(20), Message: "initial"}),
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := mustLogStore(t, gdFiles).UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name: head,
				Old:  reference.ExpectID(id1),
				New:  reference.SetDirect(id2),
				Log:  opt.Of(reflog.Input{Committer: sampleIdent(30), Message: "advance"}),
			}},
		}); err != nil {
			t.Fatal(err)
		}

		gdReftable, err := gitdir.OpenReferences(ctx, repoGitDir, object.SHA1, gitdir.ReferenceOptions{
			Backend:  gitdir.RefBackendReftable,
			Reftable: refreftable.DefaultOptions(),
		})
		if err != nil {
			t.Fatal(err)
		}

		if err := reflog.Migrate(ctx, gdFiles, gdReftable, reflog.MigrateOptions{}); err != nil {
			t.Fatalf("Migrate(gdFiles -> gdReftable) failed: %v", err)
		}

		headVal, err := gdReftable.Lookup(ctx, head)
		if err != nil || !headVal.IsSymbolic() || headVal.Target() != mainBranch {
			t.Fatalf("gdReftable Lookup(HEAD) = (%v, %v), want symref -> %s", headVal, err, mainBranch)
		}
		mainVal, err := gdReftable.Lookup(ctx, mainBranch)
		if err != nil || !mainVal.IsDirect() || mainVal.TargetID() != id2 {
			t.Fatalf("gdReftable Lookup(main) = (%v, %v), want %s", mainVal, err, id2)
		}
		filesMainHist, err := mustLogStore(t, gdFiles).History(ctx, mainBranch)
		if err != nil {
			t.Fatal(err)
		}
		rtMainHist, err := mustLogStore(t, gdReftable).History(ctx, mainBranch)
		if err != nil || !slices.Equal(filesMainHist, rtMainHist) {
			t.Fatalf("gdReftable History(main) = (%+v, %v), want %+v", rtMainHist, err, filesMainHist)
		}
		filesHeadHist, err := mustLogStore(t, gdFiles).History(ctx, head)
		if err != nil {
			t.Fatal(err)
		}
		rtHeadHist, err := mustLogStore(t, gdReftable).History(ctx, head)
		if err != nil || !slices.Equal(filesHeadHist, rtHeadHist) {
			t.Fatalf("gdReftable History(HEAD) = (%+v, %v), want %+v", rtHeadHist, err, filesHeadHist)
		}
	})
}

func TestReferenceStoreHasDeclaredWorktreesAndRepositoryAssembly(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-registry-authority",
		"REQ-repository-open-mismatch",
	)

	ctx := context.Background()
	var nilStore *gitdir.ReferenceStore
	if has, err := nilStore.HasDeclaredWorktrees(); err != nil || has {
		t.Fatalf("nil ReferenceStore.HasDeclaredWorktrees() = (%v, %v), want (false, nil)", has, err)
	}

	commonDir := t.TempDir()
	refStore, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
		Backend: gitdir.RefBackendFiles,
		Files:   nativeFilesOptions(),
	})
	if err != nil {
		t.Fatalf("OpenReferences: %v", err)
	}

	// Absent <commonDir>/worktrees -> false, nil, and repository.New succeeds without Registry.
	if has, err := refStore.HasDeclaredWorktrees(); err != nil || has {
		t.Fatalf("absent worktrees dir HasDeclaredWorktrees() = (%v, %v), want (false, nil)", has, err)
	}
	objs := newTestMemStore(object.SHA1)
	if _, err := repository.New(objs, refStore, repository.Options{}); err != nil {
		t.Fatalf("repository.New without declared worktrees failed: %v", err)
	}

	// Empty <commonDir>/worktrees or dotfile/file-only entries -> false, nil.
	wtRoot := filepath.Join(commonDir, "worktrees")
	if err := os.MkdirAll(filepath.Join(wtRoot, ".tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtRoot, "README"), []byte("note"), 0o644); err != nil {
		t.Fatal(err)
	}
	if has, err := refStore.HasDeclaredWorktrees(); err != nil || has {
		t.Fatalf("empty/dotfile worktrees dir HasDeclaredWorktrees() = (%v, %v), want (false, nil)", has, err)
	}

	// Non-dotfile directory <commonDir>/worktrees/wt1 -> true, nil, and repository.New with nil Registry fails with ErrInconsistentParts.
	if err := os.MkdirAll(filepath.Join(wtRoot, "wt1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if has, err := refStore.HasDeclaredWorktrees(); err != nil || !has {
		t.Fatalf("with worktrees/wt1 HasDeclaredWorktrees() = (%v, %v), want (true, nil)", has, err)
	}
	var incErr *repository.InconsistentPartsError
	_, err = repository.New(objs, refStore, repository.Options{})
	if !errors.Is(err, repository.ErrInconsistentParts) || !errors.As(err, &incErr) || incErr.Part != "worktree-registry" {
		t.Fatalf("repository.New with declared worktree and nil Registry = %v (%+v), want ErrInconsistentParts(worktree-registry)", err, incErr)
	}

	// Non-directory file at <commonDir>/worktrees -> reference.ErrStorageFailure.
	badCommonDir := t.TempDir()
	badRefStore, err := gitdir.OpenReferences(ctx, badCommonDir, object.SHA1, gitdir.ReferenceOptions{
		Backend: gitdir.RefBackendFiles,
		Files:   nativeFilesOptions(),
	})
	if err != nil {
		t.Fatalf("OpenReferences(bad): %v", err)
	}
	if err := os.WriteFile(filepath.Join(badCommonDir, "worktrees"), []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := badRefStore.HasDeclaredWorktrees(); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("file at <commonDir>/worktrees HasDeclaredWorktrees() = %v, want reference.ErrStorageFailure", err)
	}
}

func TestOpenReferencesSeparateStorageRootAndWorktreeRouting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := sampleID(object.SHA1, 0x31)
	id2 := sampleID(object.SHA1, 0x32)

	// NUL byte in StorageRoot fails with reference.ErrStorageFailure.
	if _, err := gitdir.OpenReferences(ctx, t.TempDir(), object.SHA1, gitdir.ReferenceOptions{
		StorageRoot: "bad\x00root",
	}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("OpenReferences(NUL StorageRoot) = %v, want reference.ErrStorageFailure", err)
	}

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		t.Run(backend.String(), func(t *testing.T) {
			t.Parallel()

			commonDir := filepath.Join(t.TempDir(), "common-git")
			storageRoot := filepath.Join(t.TempDir(), "ext-ref-storage")
			wt1StorageDir := filepath.Join(storageRoot, "worktrees", "wt1")
			if err := os.MkdirAll(commonDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(wt1StorageDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if backend == gitdir.RefBackendReftable {
				for _, d := range []string{storageRoot, wt1StorageDir} {
					if err := os.MkdirAll(filepath.Join(d, "reftable"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}

			mainRefs, err := gitdir.OpenReferences(ctx, commonDir+string(filepath.Separator)+".", object.SHA1, gitdir.ReferenceOptions{
				StorageRoot: storageRoot + string(filepath.Separator) + ".",
				Backend:     backend,
			})
			if err != nil {
				t.Fatalf("OpenReferences: %v", err)
			}
			if mainRefs.CommonDir() != filepath.Clean(commonDir) {
				t.Fatalf("CommonDir() = %q, want %q", mainRefs.CommonDir(), filepath.Clean(commonDir))
			}
			if mainRefs.StorageRoot() != filepath.Clean(storageRoot) {
				t.Fatalf("StorageRoot() = %q, want %q", mainRefs.StorageRoot(), filepath.Clean(storageRoot))
			}

			// HasDeclaredWorktrees inspects <CommonDir>/worktrees, NOT <StorageRoot>/worktrees!
			if has, err := mainRefs.HasDeclaredWorktrees(); err != nil || has {
				t.Fatalf("HasDeclaredWorktrees() with only <StorageRoot>/worktrees/wt1 = (%v, %v), want (false, nil)", has, err)
			}
			if err := os.MkdirAll(filepath.Join(commonDir, "worktrees", "wt1"), 0o755); err != nil {
				t.Fatal(err)
			}
			if has, err := mainRefs.HasDeclaredWorktrees(); err != nil || !has {
				t.Fatalf("HasDeclaredWorktrees() with <CommonDir>/worktrees/wt1 = (%v, %v), want (true, nil)", has, err)
			}

			// Shared and linked-worktree references read/write under StorageRoot, leaving CommonDir untouched.
			wt1Refs, err := mainRefs.OpenWorktree(ctx, wt1StorageDir, "wt1")
			if err != nil {
				t.Fatalf("OpenWorktree: %v", err)
			}
			if wt1Refs.CommonDir() != filepath.Clean(commonDir) || wt1Refs.StorageRoot() != filepath.Clean(storageRoot) {
				t.Fatalf("wt1 CommonDir/StorageRoot = (%q, %q), want (%q, %q)",
					wt1Refs.CommonDir(), wt1Refs.StorageRoot(), filepath.Clean(commonDir), filepath.Clean(storageRoot))
			}

			if err := reference.Apply(ctx, wt1Refs,
				reference.Update{Name: reference.MustNewName("refs/heads/main"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id1)},
				reference.Update{Name: reference.MustNewName("HEAD"), Old: reference.ExpectNoRef(), New: reference.SetDirect(id2), NoDeref: true},
			); err != nil {
				t.Fatalf("wt1 Apply: %v", err)
			}

			gotMain, err := mainRefs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
			if err != nil || gotMain.TargetID() != id1 {
				t.Fatalf("mainRefs.Lookup(refs/heads/main) = (%v, %v), want %s", gotMain, err, id1)
			}
			gotWTHEAD, err := wt1Refs.Lookup(ctx, reference.MustNewName("HEAD"))
			if err != nil || gotWTHEAD.TargetID() != id2 {
				t.Fatalf("wt1Refs.Lookup(HEAD) = (%v, %v), want %s", gotWTHEAD, err, id2)
			}
			if _, err := mainRefs.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(err, reference.ErrNotExist) {
				t.Fatalf("mainRefs.Lookup(HEAD) = %v, want ErrNotExist", err)
			}
			if _, statErr := os.Stat(filepath.Join(commonDir, "refs")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("CommonDir/refs must not be created when StorageRoot is separate: %v", statErr)
			}
			if _, statErr := os.Stat(filepath.Join(commonDir, "reftable")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("CommonDir/reftable must not be created when StorageRoot is separate: %v", statErr)
			}
		})
	}
}

func TestReferenceStoreBatchCoordinatorAndPreLockInvalidFirst(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-reference-invalid-first",
		"REQ-repository-directory-migrate-exclusion",
	)
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	id1 := sampleID(object.SHA1, 0x71)

	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		t.Run(backend.String(), func(t *testing.T) {
			t.Parallel()
			commonDir, _, _ := initGitdirLayout(t, backend)
			rs, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
				Backend: backend,
			})
			if err != nil {
				t.Fatalf("OpenReferences: %v", err)
			}

			// Verify BatchCoordinator is preserved across ValidatorBindable, RawView, and WrapValidator!
			for label, view := range map[string]reference.Store{
				"direct":         rs,
				"with-validator": rs.WithValidator(nil),
				"raw-view":       reference.RawView(rs),
				"wrap-validator": reference.WrapValidator(rs, reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return nil })),
			} {
				bc, ok := reference.UnwrapAs[reference.BatchCoordinator](view)
				if !ok || bc == nil {
					t.Fatalf("%s: expected reference.BatchCoordinator via UnwrapAs", label)
				}
				cCtx, release, cErr := bc.AcquireBatchCoordination(ctx, opt.Val[time.Duration]{})
				if cErr != nil {
					t.Fatalf("%s: AcquireBatchCoordination: %v", label, cErr)
				}
				// Re-entrant acquisition on cCtx succeeds immediately without deadlocking!
				_, innerRelease, innerErr := bc.AcquireBatchCoordination(cCtx, opt.Val[time.Duration]{})
				if innerErr != nil {
					release()
					t.Fatalf("%s: re-entrant AcquireBatchCoordination: %v", label, innerErr)
				}
				innerRelease()
				release()
			}

			// Invalid operand names and mismatched hash formats beat cancelled ctx on Update and history ops!
			if _, err := rs.Update(canceledCtx, reference.Batch{
				Updates: []reference.Update{{Name: reference.RawName("refs/heads/bad\n"), New: reference.SetDirect(id1)}},
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("Update(canceledCtx, bad name) = %v, want ErrInvalidName", err)
			}
			sha256ID := sampleID(object.SHA256, 0x72)
			if _, err := rs.Update(canceledCtx, reference.Batch{
				Updates: []reference.Update{{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(sha256ID)}},
			}); !errors.Is(err, reference.ErrInvalidNewValue) {
				t.Fatalf("Update(canceledCtx, wrong format ID) = %v, want ErrInvalidNewValue", err)
			}
			app, _ := reference.UnwrapAs[reflog.Appender](rs)
			if err := app.AppendHistory(canceledCtx, reflog.AppendRequest{
				Name: reference.RawName("refs/heads/bad\n"),
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("AppendHistory(canceledCtx, bad name) = %v, want ErrInvalidName", err)
			}
			del, _ := reference.UnwrapAs[reflog.Deleter](rs)
			if _, err := del.DeleteHistory(canceledCtx, reflog.DeleteRequest{
				Name:      reference.RawName("refs/heads/bad\n"),
				RemoveAll: true,
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("DeleteHistory(canceledCtx, bad name) = %v, want ErrInvalidName", err)
			}
			tr, _ := reference.UnwrapAs[reflog.Transferrer](rs)
			if _, err := tr.TransferHistory(canceledCtx, reflog.TransferRequest{
				Source:      reference.RawName("refs/heads/bad\n"),
				Destination: reference.MustNewName("refs/heads/dst"),
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("TransferHistory(canceledCtx, bad source) = %v, want ErrInvalidName", err)
			}
		})
	}
}

func TestReferenceStoreReftableCloseRespectsPeerOwnership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	commonDir := filepath.Join(t.TempDir(), "common.git")
	wtDir := filepath.Join(commonDir, "worktrees", "wt1")
	if err := os.MkdirAll(filepath.Join(commonDir, "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wtDir, "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}

	mainStore, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, gitdir.ReferenceOptions{
		Backend:  gitdir.RefBackendReftable,
		Reftable: refreftable.DefaultOptions(),
	})
	if err != nil {
		t.Fatalf("OpenReferences(main): %v", err)
	}
	defer func() { _ = mainStore.Close() }()

	wtStore, err := mainStore.OpenWorktree(ctx, wtDir, "wt1")
	if err != nil {
		t.Fatalf("OpenWorktree(wt1): %v", err)
	}

	id1 := sampleID(object.SHA1, 0x31)
	sharedRef := reference.MustNewName("refs/heads/shared")
	headRef := reference.MustNewName("HEAD")
	if _, err := wtStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: sharedRef, New: reference.SetDirect(id1)},
			{Name: headRef, NoDeref: true, New: reference.SetDirect(id1)},
		},
	}); err != nil {
		t.Fatalf("wtStore.Update: %v", err)
	}

	// Closing a linked worktree peer closes its own private stack without closing the borrowed shared stack,
	// and marks the peer view itself closed for BOTH private and shared ref operations.
	if err := wtStore.Close(); err != nil {
		t.Fatalf("wtStore.Close: %v", err)
	}
	if _, err := wtStore.Lookup(ctx, headRef); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("wtStore.Lookup(HEAD) after peer Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := wtStore.Lookup(ctx, sharedRef); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("wtStore.Lookup(shared) after peer Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if err := wtStore.Each(ctx, "", func(reference.Ref) error { return nil }); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("wtStore.Each after peer Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if _, err := wtStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: sharedRef, New: reference.SetDirect(id1)}},
	}); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("wtStore.Update(shared) after peer Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	if hr, ok := reference.UnwrapAs[reflog.Reader](wtStore); ok {
		if _, err := hr.History(ctx, sharedRef); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
			t.Fatalf("wtStore.History(shared) after peer Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
		}
	}
	if _, err := wtStore.OpenWorktree(ctx, wtDir, "wt1"); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("wtStore.OpenWorktree after peer Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	// CleanUnlisted on a closed peer whose worktreeDir was removed must fail with
	// fs.ErrClosed (ahead of acquireMutationCoord's check-worktree-dir stat), while
	// invalid LockTimeout and canceled ctx still take precedence.
	type reftableCleaner interface {
		CleanUnlisted(context.Context, reftable.CleanupOptions) (reftable.CleanupResult, error)
	}
	cl, ok := reference.UnwrapAs[reftableCleaner](wtStore)
	if !ok || cl == nil {
		t.Fatal("expected CleanUnlisted capability on reftable ReferenceStore")
	}
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatalf("RemoveAll(wtDir): %v", err)
	}
	if _, err := cl.CleanUnlisted(ctx, reftable.CleanupOptions{}); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("wtStore.CleanUnlisted after peer Close + RemoveAll = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	var invOpt *reftable.InvalidOptionsError
	if _, err := cl.CleanUnlisted(ctx, reftable.CleanupOptions{LockTimeout: opt.Of(-time.Second)}); !errors.As(err, &invOpt) {
		t.Fatalf("wtStore.CleanUnlisted(negative LockTimeout) after peer Close = %v, want *reftable.InvalidOptionsError ahead of fs.ErrClosed", err)
	}
	// Precedence: invalid name and canceled ctx still beat fs.ErrClosed on a closed peer view.
	if _, err := wtStore.Lookup(ctx, reference.RawName("refs/heads/bad\n")); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("wtStore.Lookup(bad name) after peer Close = %v, want ErrInvalidName", err)
	}
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := wtStore.Lookup(cCtx, sharedRef); !errors.Is(err, context.Canceled) {
		t.Fatalf("wtStore.Lookup(canceledCtx) after peer Close = %v, want context.Canceled", err)
	}
	if _, err := cl.CleanUnlisted(cCtx, reftable.CleanupOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("wtStore.CleanUnlisted(canceledCtx) after peer Close = %v, want context.Canceled", err)
	}
	// mainStore must remain completely healthy for reads and writes.
	if val, err := mainStore.Lookup(ctx, sharedRef); err != nil || val.TargetID() != id1 {
		t.Fatalf("mainStore.Lookup(shared) after peer Close = (%v, %v), want %s", val, err, id1)
	}
	id2 := sampleID(object.SHA1, 0x32)
	if _, err := mainStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: sharedRef, New: reference.SetDirect(id2)}},
	}); err != nil {
		t.Fatalf("mainStore.Update(shared) after peer Close: %v", err)
	}

	// Closing mainStore closes the owned shared stack cleanly and is idempotent.
	if err := mainStore.Close(); err != nil {
		t.Fatalf("mainStore.Close #1: %v", err)
	}
	if err := mainStore.Close(); err != nil {
		t.Fatalf("mainStore.Close #2: %v", err)
	}
	if _, err := mainStore.Lookup(ctx, sharedRef); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("mainStore.Lookup(shared) after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
}
