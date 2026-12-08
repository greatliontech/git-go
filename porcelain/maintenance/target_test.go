package maintenance_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/stipulator/stipulate"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"pgregory.net/rapid"
)

type narrowUnformattedObjectReader struct {
	objs map[object.ID]object.Object
}

func (r *narrowUnformattedObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, ok := r.objs[id]
	if !ok {
		return nil, object.ErrNotFound
	}
	return obj, nil
}

func (r *narrowUnformattedObjectReader) Each(ctx context.Context, fn func(object.ID) error) error {
	for id := range r.objs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

type narrowUnformattedRefReader struct {
	refs map[reference.Name]reference.Value
}

func (r *narrowUnformattedRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	v, ok := r.refs[name]
	if !ok {
		return reference.Value{}, reference.ErrNotExist
	}
	return v, nil
}

func (r *narrowUnformattedRefReader) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	for name, val := range r.refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(prefix) > 0 && (len(name.String()) < len(prefix) || name.String()[:len(prefix)] != prefix) {
			continue
		}
		if err := fn(reference.Ref{Name: name.String(), Value: val}); err != nil {
			return err
		}
	}
	return nil
}

type customOverrideObjectReader struct {
	reader     object.Reader
	looseCount int
}

func (c *customOverrideObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return c.reader.Object(ctx, id)
}

func (c *customOverrideObjectReader) UnwrapStore() object.Reader {
	return c.reader
}

func (c *customOverrideObjectReader) CountLooseUpTo(_ context.Context, limit int) (int, bool, error) {
	if limit > 0 && c.looseCount >= limit {
		return limit, true, nil
	}
	return c.looseCount, false, nil
}

type customOverrideRefReader struct {
	store       reference.Store
	measurement maintenance.FilesPackMeasurement
}

func (c *customOverrideRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return c.store.Lookup(ctx, name)
}

func (c *customOverrideRefReader) UnwrapStore() reference.Store {
	return c.store
}

func (c *customOverrideRefReader) MeasurePackRefs(context.Context, maintenance.FilesMeasurePackOptions) (maintenance.FilesPackMeasurement, error) {
	return c.measurement, nil
}

func (c *customOverrideRefReader) PackRefs(context.Context, maintenance.FilesPackOptions) (maintenance.FilesPackResult, error) {
	return maintenance.FilesPackResult{}, nil
}

type staticPruneInquirer struct {
	inq maintenance.WorktreePruneInquiry
}

func (s staticPruneInquirer) InquirePrune(context.Context, time.Time) (maintenance.WorktreePruneInquiry, error) {
	return s.inq, nil
}

func TestTargetBuildersFormatAndEventSink(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-inputs",
		"REQ-maintenance-events",
	)
	ctx := context.Background()

	// Empty target fails validation with ErrInvalidOptions.
	var empty maintenance.Target
	if _, err := empty.Format(); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("empty.Format() err = %v, want ErrInvalidOptions", err)
	}
	if _, err := maintenance.ForRepository(nil); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) err = %v, want ErrInvalidOptions", err)
	}
	_ = maintenance.DefaultPostCommandOptions(time.Unix(1_700_000_000, 0).UTC())
	_ = maintenance.DefaultTaskSelectionOptions()
	_ = maintenance.DefaultCommitGraphExpireOptions()
	_ = maintenance.DefaultMIDXBitmapWriteOptions()
	_ = maintenance.DefaultPackBitmapWriteOptions()
	_ = maintenance.DefaultFilesMeasurePackOptions()
	_ = maintenance.DefaultFilesPackOptions()
	_ = maintenance.DefaultRegisterOptions()
	_ = maintenance.DefaultUnregisterOptions()

	// Format-only target with zero capabilities fails operation validation with ErrInvalidOptions.
	fmtOnly := mustForStores(t, nil, nil, object.SHA1)
	if _, err := maintenance.PlanGCThreshold(ctx, fmtOnly, 6700, 50); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("PlanGCThreshold(fmtOnly) err = %v, want ErrInvalidOptions", err)
	}
	if _, err := empty.WithFormat(object.Format(99)).Format(); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("invalid Format(99) err = %v, want ErrInvalidOptions", err)
	}

	// Format mismatch across direct stores or explicit Format fails with object.ErrFormatMismatch.
	s1, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	r256, storeErr2 := refmem.New(object.SHA256, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	if _, err := maintenance.ForStores(s1, r256, object.FormatUnset); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(s1, r256) err = %v, want object.ErrFormatMismatch", err)
	}
	if _, err := maintenance.ForStores(s1, nil, object.SHA256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(s1, SHA256) err = %v, want object.ErrFormatMismatch", err)
	}

	// Narrow unformatted readers require an explicit Format in ForStores or WithFormat.
	roObjs := &narrowUnformattedObjectReader{}
	roRefs := &narrowUnformattedRefReader{}
	if _, err := maintenance.ForStores(roObjs, roRefs, object.FormatUnset); !errors.Is(err, maintenance.ErrInvalidOptions) {
		t.Fatalf("ForStores(unformatted without Format) err = %v, want ErrInvalidOptions", err)
	}
	unfmtTgt := mustForStores(t, roObjs, roRefs, object.SHA1)
	if gotFmt, err := unfmtTgt.Format(); err != nil || gotFmt != object.SHA1 {
		t.Fatalf("unfmtTgt.Format() = (%v, %v), want SHA1", gotFmt, err)
	}

	// Valid SHA-256 direct stores target + builders + validator-wrapped RawReferences stripping.
	s256, storeErr3 := objmem.New(object.SHA256, objmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("objmem.New: %v", storeErr3)
	}
	rrStore, err := rerere.NewMemStore(object.SHA256)
	if err != nil {
		t.Fatalf("NewMemStore: %v", err)
	}
	commonMem := filetree.NewMem(filetree.MemOptions{})
	objMem := filetree.NewMem(filetree.MemOptions{})
	tgt := mustForStores(t, s256, r256, object.FormatUnset).
		WithCommonTree(commonMem).
		WithObjectsTree(objMem).
		WithRerere(rrStore)
	gotFmt, err := tgt.Format()
	if err != nil || gotFmt != object.SHA256 {
		t.Fatalf("tgt.Format() = (%v, %v), want SHA256", gotFmt, err)
	}
	if tgt.Repository() != nil || tgt.Objects() != s256 || tgt.RawObjects() != s256 || tgt.References() != r256 || tgt.RawReferences() != r256 || tgt.RerereStore() != rrStore {
		t.Fatalf("ForStores accessors returned unexpected values")
	}

	// Repository target + Worktrees accessor + validator-wrapped RawReferences stripping + WithFormat mismatch check.
	repo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	wrappedRefs := repo.References()
	wrappedTgt := mustForStores(t, repo.Objects(), wrappedRefs, object.FormatUnset)
	if wrappedTgt.References() != wrappedRefs {
		t.Fatalf("wrappedTgt.References() did not retain validator wrapper")
	}
	if rawStore, ok := wrappedTgt.RawReferences().(reference.Store); !ok || reference.ValidatorOf(rawStore) != nil {
		t.Fatalf("wrappedTgt.RawReferences() did not strip validator wrapper")
	}

	wt, err := repo.Worktree(ctx)
	if err != nil {
		t.Fatalf("repo.Worktree: %v", err)
	}
	reg, _ := gitdir.RegistryOf(repo)
	repoTgt := mustForRepo(t, repo).WithWorktree(wt)
	if f, fErr := repoTgt.Format(); fErr != nil || f != object.SHA1 {
		t.Fatalf("repoTgt.Format() = (%v, %v)", f, fErr)
	}
	if repoTgt.Repository() != repo || repoTgt.Worktrees() == nil {
		t.Fatalf("repoTgt accessors mismatch")
	}
	if _, fErr := repoTgt.WithFormat(object.SHA256).Format(); !errors.Is(fErr, object.ErrFormatMismatch) {
		t.Fatalf("repoTgt.WithFormat(SHA256) err = %v, want object.ErrFormatMismatch", fErr)
	}
	storesWithMgr := mustForStores(t, nil, nil, object.SHA1).WithWorktrees(reg)
	if storesWithMgr.Worktrees() != reg {
		t.Fatalf("WithWorktrees accessor mismatch")
	}

	// EventKind labels and EventSinkFunc guards.
	wantKinds := map[maintenance.EventKind]string{
		maintenance.EventTaskStart: "task-start",
		maintenance.EventTaskSkip:  "task-skip",
		maintenance.EventTaskDone:  "task-done",
		maintenance.EventStep:      "step",
		maintenance.EventNotice:    "notice",
		maintenance.EventKind(99):  "unknown",
	}
	for k, want := range wantKinds {
		if got := k.String(); got != want {
			t.Fatalf("EventKind(%d).String() = %q, want %q", k, got, want)
		}
	}

	var nilSink maintenance.EventSinkFunc
	nilSink.OnEvent(ctx, maintenance.Event{Kind: maintenance.EventStep})

	var captured []maintenance.Event
	sink := maintenance.EventSinkFunc(func(_ context.Context, ev maintenance.Event) {
		captured = append(captured, ev)
	})
	sink.OnEvent(ctx, maintenance.Event{Kind: maintenance.EventNotice, Task: maintenance.TaskGC, Message: "ok"})
	if len(captured) != 1 || captured[0].Message != "ok" {
		t.Fatalf("captured = %+v", captured)
	}

	defer func() {
		if recover() == nil {
			t.Fatalf("expected panic on nil ctx in EventSinkFunc.OnEvent")
		}
	}()
	//nolint:staticcheck // intentional nil context misuse check
	sink.OnEvent(nil, maintenance.Event{})
}

func TestRefPeelerFuncAndCommitGraphWriteOptionsValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilPeeler maintenance.RefPeelerFunc
	if _, _, err := nilPeeler.Peel(ctx, object.ID{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil RefPeelerFunc.Peel err = %v, want object.ErrCapabilityUnavailable", err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	called := false
	peeler := maintenance.RefPeelerFunc(func(_ context.Context, id object.ID) (object.ID, bool, error) {
		called = true
		return id, true, nil
	})
	if _, _, err := peeler.Peel(cancelledCtx, object.ID{}); !errors.Is(err, context.Canceled) || called {
		t.Fatalf("cancelled RefPeelerFunc.Peel err = %v, called = %v", err, called)
	}

	sampleBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("peel-target"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	gotID, isTag, err := peeler.Peel(ctx, sampleBlob.ID())
	if err != nil || !isTag || gotID != sampleBlob.ID() {
		t.Fatalf("peeler.Peel = (%v, %v, %v)", gotID, isTag, err)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic on nil ctx in RefPeelerFunc.Peel")
			}
		}()
		//nolint:staticcheck // intentional nil context misuse check
		_, _, _ = peeler.Peel(nil, sampleBlob.ID())
	}()

	def := maintenance.DefaultCommitGraphWriteOptions()
	if err := def.Validate(); err != nil {
		t.Fatalf("DefaultCommitGraphWriteOptions().Validate() = %v", err)
	}
	if def.Selection != commitgraph.SelectReachable || def.Split != commitgraph.SplitNone || def.SizeMultiple != 2 || def.MaxNewFilters != -1 {
		t.Fatalf("unexpected DefaultCommitGraphWriteOptions: %+v", def)
	}

	invalidCases := []func(*maintenance.CommitGraphWriteOptions){
		func(o *maintenance.CommitGraphWriteOptions) { o.Selection = commitgraph.SelectionMode(99) },
		func(o *maintenance.CommitGraphWriteOptions) { o.Split = commitgraph.SplitMode(99) },
		func(o *maintenance.CommitGraphWriteOptions) { o.ChangedPaths = commitgraph.ChangedPathsMode(99) },
		func(o *maintenance.CommitGraphWriteOptions) { o.SizeMultiple = -1 },
		func(o *maintenance.CommitGraphWriteOptions) { o.MaxCommits = -1 },
		func(o *maintenance.CommitGraphWriteOptions) { o.BloomHashVersion = commitgraph.BloomHashVersion(99) },
		func(o *maintenance.CommitGraphWriteOptions) { o.PackIndexes = []string{"../escape.idx"} },
		func(o *maintenance.CommitGraphWriteOptions) { o.PackIndexes = []string{"pack-ok.idx"} },
		func(o *maintenance.CommitGraphWriteOptions) {
			o.Selection = commitgraph.SelectPackCommits
			o.Commits = []object.ID{sampleBlob.ID()}
		},
	}
	for i, mutate := range invalidCases {
		o := def
		mutate(&o)
		if vErr := o.Validate(); vErr == nil {
			t.Fatalf("invalidCases[%d] unexpectedly passed Validate(): %+v", i, o)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		o := maintenance.CommitGraphWriteOptions{
			Selection:        commitgraph.SelectionMode(rapid.Uint8Range(0, 5).Draw(rt, "sel")),
			Split:            commitgraph.SplitMode(rapid.Uint8Range(0, 4).Draw(rt, "split")),
			ChangedPaths:     commitgraph.ChangedPathsMode(rapid.Uint8Range(0, 4).Draw(rt, "cp")),
			SizeMultiple:     rapid.IntRange(-2, 4).Draw(rt, "mult"),
			MaxCommits:       rapid.IntRange(-2, 100).Draw(rt, "maxC"),
			BloomHashVersion: commitgraph.BloomHashVersion(rapid.Uint8Range(0, 4).Draw(rt, "bloom")),
		}
		if rapid.Bool().Draw(rt, "hasCommits") {
			o.Commits = []object.ID{sampleBlob.ID()}
		}
		if rapid.Bool().Draw(rt, "hasPacks") {
			o.PackIndexes = []string{rapid.SampledFrom([]string{"pack-a.idx", "", "sub/pack.idx"}).Draw(rt, "packName")}
		}

		wantOK := o.Selection.Valid() &&
			o.Split.Valid() &&
			o.ChangedPaths.Valid() &&
			o.SizeMultiple >= 0 &&
			o.MaxCommits >= 0 &&
			(o.BloomHashVersion == 0 || o.BloomHashVersion.Valid())
		if wantOK {
			for _, p := range o.PackIndexes {
				if p == "" || p == "." || p == ".." || p == "sub/pack.idx" {
					wantOK = false
				}
			}
		}
		if wantOK {
			if o.Selection == commitgraph.SelectPackCommits {
				wantOK = len(o.Commits) == 0
			} else {
				wantOK = len(o.PackIndexes) == 0
			}
		}
		gotErr := o.Validate()
		if (gotErr == nil) != wantOK {
			rt.Fatalf("opts=%+v: Validate()=%v, wantOK=%v", o, gotErr, wantOK)
		}
	})
}

func TestReadOnlyWriteLostFoundAndCustomCapabilityPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// 1. Read-only WriteLostFound over narrow unformatted object.Reader + reference.Reader
	// (neither object.Store nor reference.Store!).
	tmpStore, storeErr4 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("objmem.New: %v", storeErr4)
	}
	reachBlob := mustPersistBlob(t, tmpStore, []byte("reachable-content\n"))
	reachTree := mustPersistTree(t, tmpStore, treeEntrySpec{Name: "r.txt", Mode: object.ModeRegular, Target: reachBlob})
	reachCommit := mustPersistCommit(t, tmpStore, reachTree, nil, "main\n", now)
	danglingBlob := mustPersistBlob(t, tmpStore, []byte("dangling-readonly-bytes"))
	danglingCommit := mustPersistCommit(t, tmpStore, reachTree, nil, "dangling\n", now.Add(-time.Hour))

	roObjs := &narrowUnformattedObjectReader{
		objs: map[object.ID]object.Object{
			reachBlob.ID():      reachBlob,
			reachTree.ID():      reachTree,
			reachCommit.ID():    reachCommit,
			danglingBlob.ID():   danglingBlob,
			danglingCommit.ID(): danglingCommit,
		},
	}
	roRefs := &narrowUnformattedRefReader{
		refs: map[reference.Name]reference.Value{
			reference.MustNewName("refs/heads/main"): reference.MustDirect(reachCommit.ID()),
		},
	}
	commonMem := filetree.NewMem(filetree.MemOptions{})
	roTarget := mustForStores(t, roObjs, roRefs, object.SHA1).WithCommonTree(commonMem)
	lfRes, err := maintenance.WriteLostFound(ctx, roTarget, maintenance.DefaultLostFoundOptions())
	if err != nil {
		t.Fatalf("WriteLostFound(narrow read-only readers): %v", err)
	}
	if len(lfRes.Written) != 2 {
		t.Fatalf("lfRes.Written = %+v, want 2 dangling exports", lfRes.Written)
	}
	rawBlob, err := commonMem.ReadFile(ctx, "lost-found/other/"+danglingBlob.ID().String())
	if err != nil || !bytes.Equal(rawBlob, []byte("dangling-readonly-bytes")) {
		t.Fatalf("exported dangling blob = (%q, %v)", rawBlob, err)
	}
	rawCommit, err := commonMem.ReadFile(ctx, "lost-found/commit/"+danglingCommit.ID().String())
	if err != nil || string(rawCommit) != danglingCommit.ID().String()+"\n" {
		t.Fatalf("exported dangling commit = (%q, %v)", rawCommit, err)
	}

	// 2. Custom capability decorators win over underlying gitdir adapters on ForStores.
	repo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	reg, _ := gitdir.RegistryOf(repo)
	overrideObjs := &customOverrideObjectReader{
		reader:     repo.RawObjects(),
		looseCount: 99,
	}
	overrideRefs := &customOverrideRefReader{
		store: repo.RawReferences(),
		measurement: maintenance.FilesPackMeasurement{
			PackedBytes:   4096,
			EligibleLoose: 77,
			Threshold:     15,
			AutoDue:       true,
		},
	}
	overrideInq := staticPruneInquirer{
		inq: maintenance.WorktreePruneInquiry{
			NativeCandidates: []maintenance.NativePruneCandidate{{ID: "wt-custom", Reason: "custom"}},
			Eligible:         []maintenance.EligibleWorktree{{ID: "wt-custom"}},
		},
	}

	overrideTgt := mustForStores(t, overrideObjs, overrideRefs, object.SHA1).
		WithWorktrees(reg).
		WithWorktreePruneInquirer(overrideInq)
	gcDec, err := maintenance.PlanGCThreshold(ctx, overrideTgt, 50, 50)
	if err != nil || !gcDec.Due || gcDec.Measured != 51 || gcDec.Precision != maintenance.CountLowerBound {
		t.Fatalf("expected custom LooseCounter (looseCount=99) to override gitdir adapter, got (%+v, %v)", gcDec, err)
	}

	planRes, err := maintenance.Plan(ctx, overrideTgt, maintenance.PlanOptions{
		Selection: maintenance.TaskSelectionOptions{
			Tasks: []maintenance.TaskName{maintenance.TaskPackRefs, maintenance.TaskWorktreePrune},
			Auto:  true,
		},
		Thresholds: maintenance.DefaultThresholds(now),
	})
	if err != nil {
		t.Fatalf("Plan(overrideTgt): %v", err)
	}
	prDec, _ := planRes.DecisionFor(maintenance.TaskPackRefs)
	if !prDec.Due || prDec.FilesPackMeasurement == nil || prDec.FilesPackMeasurement.EligibleLoose != 77 {
		t.Fatalf("expected custom FilesRefPacker (EligibleLoose=77) to override gitdir adapter, got %+v", prDec)
	}
	wpDec, _ := planRes.DecisionFor(maintenance.TaskWorktreePrune)
	if !wpDec.Due || wpDec.WorktreeNativeCount != 1 || wpDec.WorktreeInquiry == nil || wpDec.WorktreeInquiry.NativeCandidates[0].ID != "wt-custom" {
		t.Fatalf("expected explicit PruneInquirer to override gitdir.Registry adapter, got %+v", wpDec)
	}
}

type wrappedWorktreeRegistry struct {
	repository.WorktreeManager
}

func (w wrappedWorktreeRegistry) UnwrapDecorator() any {
	return w.WorktreeManager
}

type scanFilteredRefReader struct {
	base    reference.Reader
	scanner reference.Scanner
	allow   func(name string) bool
}

func (r *scanFilteredRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if r.allow != nil && !r.allow(name.String()) {
		return reference.Value{}, reference.ErrNotExist
	}
	return r.base.Lookup(ctx, name)
}

func (r *scanFilteredRefReader) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return r.scanner.Each(ctx, prefix, func(ref reference.Ref) error {
		if r.allow != nil && !r.allow(ref.Name) {
			return nil
		}
		return fn(ref)
	})
}

type readOnlyRefReaderWithHistory struct {
	refs      map[reference.Name]reference.Value
	broken    []reference.Ref
	histories map[reference.Name][]reflog.Entry
}

func (r *readOnlyRefReaderWithHistory) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	v, ok := r.refs[name]
	if !ok {
		return reference.Value{}, reference.ErrNotExist
	}
	return v, nil
}

func (r *readOnlyRefReaderWithHistory) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	for _, br := range r.broken {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(prefix) > 0 && (len(br.Name) < len(prefix) || br.Name[:len(prefix)] != prefix) {
			continue
		}
		if err := fn(br); err != nil {
			return err
		}
	}
	for name, val := range r.refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw := name.String()
		if len(prefix) > 0 && (len(raw) < len(prefix) || raw[:len(prefix)] != prefix) {
			continue
		}
		if err := fn(reference.Ref{Name: raw, Value: val}); err != nil {
			return err
		}
	}
	return nil
}

func (r *readOnlyRefReaderWithHistory) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, ok := r.histories[name]
	if !ok {
		return nil, reference.ErrNotExist
	}
	return entries, nil
}

func TestWrappedObjectStoreAndWorktreeRegistryCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-inputs",
		"REQ-maintenance-storage-capabilities",
	)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	exerciseTarget := func(t *testing.T, makeTarget func(*repository.Repository, object.Store, *replace.Map, repository.WorktreeManager) maintenance.Target) {
		t.Helper()
		repo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
		reg, _ := gitdir.RegistryOf(repo)

		b1 := mustPersistBlob(t, repo.RawObjects(), []byte("base-blob\n"))
		tr1 := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "a.txt", Mode: object.ModeRegular, Target: b1})
		c1 := mustPersistCommit(t, repo.RawObjects(), tr1, nil, "c1\n", now.Add(-time.Hour))

		bRepl := mustPersistBlob(t, repo.RawObjects(), []byte("replacement-blob\n"))
		trRepl := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "a.txt", Mode: object.ModeRegular, Target: bRepl})
		cRepl := mustPersistCommit(t, repo.RawObjects(), trRepl, nil, "c1-replaced\n", now.Add(-30*time.Minute))

		b2 := mustPersistBlob(t, repo.RawObjects(), []byte("tip-blob\n"))
		tr2 := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "a.txt", Mode: object.ModeRegular, Target: b2})
		c2 := mustPersistCommit(t, repo.RawObjects(), tr2, []object.Commit{c1}, "c2\n", now)

		mustSetDirectRef(t, repo.References(), "refs/heads/main", c2.ID())
		mustSetDirectRef(t, repo.RawReferences(), "HEAD", c2.ID())
		replRef, err := replace.RefName(c1.ID())
		if err != nil {
			t.Fatalf("ReplacementName: %v", err)
		}
		mustSetDirectRef(t, repo.RawReferences(), replRef.String(), cRepl.ID())

		replMap, err := replace.NewMap(object.SHA1, replace.Entry{
			OriginalID: c1.ID(),
			TargetID:   cRepl.ID(),
			RefName:    replRef.String(),
		})
		if err != nil {
			t.Fatalf("replace.NewMap: %v", err)
		}
		validatedStore := object.WrapValidator(repo.RawObjects(), object.ValidatorFunc(func(_ context.Context, _ object.Object) error {
			return nil
		}))
		tgt := makeTarget(repo, validatedStore, replMap, wrappedWorktreeRegistry{WorktreeManager: reg})

		planOpts := maintenance.DefaultPlanOptions(now)
		planOpts.Selection.Tasks = []maintenance.TaskName{
			maintenance.TaskGC,
			maintenance.TaskLooseObjects,
			maintenance.TaskIncrementalRepack,
			maintenance.TaskGeometricRepack,
			maintenance.TaskCommitGraph,
			maintenance.TaskWorktreePrune,
		}
		if _, err := maintenance.Plan(ctx, tgt, planOpts); err != nil {
			t.Fatalf("Plan over wrapped ObjectStore + Registry failed: %v", err)
		}

		gcOpts := maintenance.DefaultGCOptions(now)
		if _, err := maintenance.GC(ctx, tgt, gcOpts); err != nil {
			t.Fatalf("GC over wrapped ObjectStore failed: %v", err)
		}

		cgOpts := maintenance.DefaultCommitGraphTaskOptions()
		cgOpts.Expire = true
		cgOpts.ExpireCutoff = now.Add(time.Hour)
		if _, err := maintenance.RunCommitGraph(ctx, tgt, cgOpts); err != nil {
			t.Fatalf("RunCommitGraph over wrapped ObjectStore failed: %v", err)
		}

		bmOpts := maintenance.DefaultBitmapTaskOptions()
		bmOpts.ScanTargetCommits = true
		if _, err := maintenance.WriteBitmaps(ctx, tgt, bmOpts); err != nil {
			t.Fatalf("WriteBitmaps over wrapped ObjectStore failed: %v", err)
		}

		repOpts := maintenance.DefaultRepairOptions()
		repRes, err := maintenance.Repair(ctx, tgt, repOpts)
		if err != nil {
			t.Fatalf("Repair over wrapped ObjectStore failed: %v", err)
		}
		if len(repRes.RebuiltPackIndexes) == 0 {
			t.Fatalf("expected Repair to rebuild at least 1 pack index, got %+v", repRes)
		}
	}

	t.Run("ForStores", func(t *testing.T) {
		exerciseTarget(t, func(repo *repository.Repository, validatedStore object.Store, replMap *replace.Map, reg repository.WorktreeManager) maintenance.Target {
			replReader, err := replace.NewReader(validatedStore, replMap)
			if err != nil {
				t.Fatalf("replace.NewReader: %v", err)
			}
			return mustForStores(t, replReader, repo.References(), object.SHA1).WithWorktrees(reg)
		})
	})

	t.Run("ForRepository", func(t *testing.T) {
		exerciseTarget(t, func(repo *repository.Repository, validatedStore object.Store, replMap *replace.Map, reg repository.WorktreeManager) maintenance.Target {
			wrappedRepo, err := repository.New(validatedStore, repo.RawReferences(), repository.Options{
				Registry: reg,
				Object: repository.ObjectOptions{
					WrapReader: func(s object.Reader) object.Reader {
						r, rErr := replace.NewReader(s, replMap)
						if rErr != nil {
							t.Fatalf("replace.NewReader: %v", rErr)
						}
						return r
					},
				},
			})
			if err != nil {
				t.Fatalf("repository.New: %v", err)
			}
			return mustForRepo(t, wrappedRepo)
		})
	})
}

func TestForStoresRootSourceUnfilteredRawRefsBrokenRefAndReaderOnlyHistory(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-inputs",
		"REQ-maintenance-collection",
	)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	repo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, true)
	objs := repo.RawObjects()

	bMain := mustPersistBlob(t, objs, []byte("main-blob\n"))
	trMain := mustPersistTree(t, objs, treeEntrySpec{Name: "m.txt", Mode: object.ModeRegular, Target: bMain})
	cMain := mustPersistCommit(t, objs, trMain, nil, "main\n", now)

	bOrig := mustPersistBlob(t, objs, []byte("orig-head-blob\n"))
	trOrig := mustPersistTree(t, objs, treeEntrySpec{Name: "o.txt", Mode: object.ModeRegular, Target: bOrig})
	cOrig := mustPersistCommit(t, objs, trOrig, nil, "orig-head\n", now.Add(-time.Hour))

	bBranchLog := mustPersistBlob(t, objs, []byte("branch-reflog-only-blob\n"))
	trBranchLog := mustPersistTree(t, objs, treeEntrySpec{Name: "l.txt", Mode: object.ModeRegular, Target: bBranchLog})
	cBranchLog := mustPersistCommit(t, objs, trBranchLog, nil, "branch-reflog\n", now.Add(-2*time.Hour))

	bHeadLog := mustPersistBlob(t, objs, []byte("head-reflog-only-blob\n"))
	trHeadLog := mustPersistTree(t, objs, treeEntrySpec{Name: "h.txt", Mode: object.ModeRegular, Target: bHeadLog})
	cHeadLog := mustPersistCommit(t, objs, trHeadLog, nil, "head-reflog\n", now.Add(-3*time.Hour))

	bDangling := mustPersistBlob(t, objs, []byte("unreferenced-collect-me\n"))

	mainName := reference.MustNewName("refs/heads/main")
	headName := reference.MustNewName("HEAD")
	origHeadName := reference.MustNewName("ORIG_HEAD")
	ident := object.Identity{
		Name:  "Reflogger",
		Email: "log@example.com",
		When:  object.RecordedTime{Seconds: now.Unix(), OffsetMinutes: 0},
	}

	// Read-only reference.Reader + reference.Scanner + reflog.Reader (WITHOUT reflog.Lister!).
	rawRO := &readOnlyRefReaderWithHistory{
		refs: map[reference.Name]reference.Value{
			headName:     reference.MustSymbolic(mainName),
			mainName:     reference.MustDirect(cMain.ID()),
			origHeadName: reference.MustDirect(cOrig.ID()),
		},
		histories: map[reference.Name][]reflog.Entry{
			mainName: {{OldID: cBranchLog.ID(), NewID: cMain.ID(), Committer: ident, Message: "reset main"}},
			headName: {{OldID: cHeadLog.ID(), NewID: cMain.ID(), Committer: ident, Message: "checkout"}},
		},
	}
	// Scan-filtered References view hides ORIG_HEAD (only refs/* visible).
	filteredRO := &scanFilteredRefReader{
		base:    rawRO,
		scanner: rawRO,
		allow: func(name string) bool {
			return len(name) >= 5 && name[:5] == "refs/"
		},
	}

	tgt := mustForStores(t, objs, filteredRO, object.SHA1).WithRawReferences(rawRO)
	pruneOpts := maintenance.DefaultPruneOptions(now)
	pruneOpts.Expire = gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll}
	if _, err := maintenance.Prune(ctx, tgt, pruneOpts); err != nil {
		t.Fatalf("Prune(unfiltered RawReferences + reflog.Reader-only): %v", err)
	}

	for label, keptID := range map[string]object.ID{
		"main":          cMain.ID(),
		"ORIG_HEAD":     cOrig.ID(),
		"branch-reflog": cBranchLog.ID(),
		"head-reflog":   cHeadLog.ID(),
	} {
		if ok, err := objs.Has(ctx, keptID); err != nil || !ok {
			t.Fatalf("expected %s root (%s) to be retained, got ok=%v err=%v", label, keptID, ok, err)
		}
	}
	if ok, err := objs.Has(ctx, bDangling.ID()); err != nil || ok {
		t.Fatalf("expected dangling blob %s to be pruned, got ok=%v err=%v", bDangling.ID(), ok, err)
	}

	// Broken reference in RawReferences surfaces *reference.CorruptError (reference.ErrCorrupt).
	brokenRO := &readOnlyRefReaderWithHistory{
		refs: map[reference.Name]reference.Value{
			mainName: reference.MustDirect(cMain.ID()),
		},
		broken: []reference.Ref{{
			Name:         "refs/heads/broken",
			Broken:       true,
			BrokenDetail: "invalid object ID in loose ref",
		}},
	}
	brokenTgt := mustForStores(t, objs, filteredRO, object.SHA1).WithRawReferences(brokenRO)
	_, err := maintenance.Prune(ctx, brokenTgt, pruneOpts)
	var cbErr *object.CallbackFailedError
	var refCorrupt *reference.CorruptError
	if !errors.As(err, &cbErr) || !errors.As(cbErr.Cause, &refCorrupt) || !errors.Is(cbErr.Cause, reference.ErrCorrupt) {
		t.Fatalf("expected Prune root-source cause to be *reference.CorruptError (reference.ErrCorrupt) on broken ref, got %T: %v", err, err)
	}
	repOpts := maintenance.DefaultRepackOptions()
	repOpts.Mode = maintenance.RewriteModeAllIntoOne
	repOpts.LocalOnly = false
	_, err = maintenance.Repack(ctx, brokenTgt, repOpts)
	refCorrupt = nil
	if !errors.As(err, &refCorrupt) || !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("expected Repack to surface *reference.CorruptError (reference.ErrCorrupt) on broken ref, got %T: %v", err, err)
	}
}

func TestForRepositoryWithBuilderOverridesAndDetachment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repo, _ := openTestRepo(t, object.SHA1, gitdir.RefBackendFiles, false)
	baseTgt := mustForRepo(t, repo)
	if baseTgt.Repository() != repo {
		t.Fatalf("ForRepository.Repository() = %v, want %v", baseTgt.Repository(), repo)
	}

	altObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	altRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	altCommon := filetree.NewMem(filetree.MemOptions{})
	altObjectsTree := filetree.NewMem(filetree.MemOptions{})

	// Overriding any constituent store or tree detaches Repository() and serves the overridden part.
	tObjs := baseTgt.WithObjects(altObjs)
	if tObjs.Repository() != nil || tObjs.Objects() != altObjs || tObjs.RawObjects() != altObjs {
		t.Fatalf("WithObjects did not detach repo or update Objects/RawObjects")
	}
	tRawObjs := baseTgt.WithRawObjects(altObjs)
	if tRawObjs.Repository() != nil || tRawObjs.RawObjects() != altObjs || tRawObjs.Objects() != repo.Objects() {
		t.Fatalf("WithRawObjects did not detach repo or update RawObjects alone")
	}
	tRefs := baseTgt.WithReferences(altRefs)
	if tRefs.Repository() != nil || tRefs.References() != altRefs || tRefs.RawReferences() != altRefs {
		t.Fatalf("WithReferences did not detach repo or update References/RawReferences")
	}
	tRawRefs := baseTgt.WithRawReferences(altRefs)
	if tRawRefs.Repository() != nil || tRawRefs.RawReferences() != altRefs || tRawRefs.References() != repo.References() {
		t.Fatalf("WithRawReferences did not detach repo or update RawReferences alone")
	}
	tCommon := baseTgt.WithCommonTree(altCommon)
	if tCommon.Repository() != nil {
		t.Fatalf("WithCommonTree did not detach Repository()")
	}
	tObjTree := baseTgt.WithObjectsTree(altObjectsTree)
	if tObjTree.Repository() != nil {
		t.Fatalf("WithObjectsTree did not detach Repository()")
	}

	// Format mismatch on overridden store is detected instead of shadowed by the original repo.
	objs256, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, fErr := baseTgt.WithObjects(objs256).Format(); !errors.Is(fErr, object.ErrFormatMismatch) {
		t.Fatalf("WithObjects(SHA256).Format() = %v, want ErrFormatMismatch", fErr)
	}

	// WithObjectsTree alone on ForRepository writes info/packs into the overridden objects tree while reading info/refs into the repository's common tree!
	b := mustPersistBlob(t, repo.RawObjects(), []byte("srv-info\n"))
	tr := mustPersistTree(t, repo.RawObjects(), treeEntrySpec{Name: "a.txt", Mode: object.ModeRegular, Target: b})
	cm := mustPersistCommit(t, repo.RawObjects(), tr, nil, "srv\n", time.Unix(1_700_000_000, 0).UTC())
	mustSetDirectRef(t, repo.References(), "refs/heads/main", cm.ID())

	if err := altObjectsTree.MkdirAll(ctx, "pack"); err != nil {
		t.Fatal(err)
	}
	if _, err := maintenance.UpdateServerInfo(ctx, tObjTree, maintenance.DefaultServerInfoTaskOptions()); err != nil {
		t.Fatalf("UpdateServerInfo(ForRepository + WithObjectsTree): %v", err)
	}
	if _, err := altObjectsTree.ReadFile(ctx, "info/packs"); err != nil {
		t.Fatalf("expected info/packs written to overridden WithObjectsTree: %v", err)
	}

	// WriteLostFound honors WithObjects override (finding dangling blob in altObjs rather than original repo).
	danglingBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("dangling-in-override\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := altObjs.Persist(ctx, danglingBlob); err != nil {
		t.Fatal(err)
	}
	lfTgt := baseTgt.WithObjects(altObjs).WithReferences(altRefs).WithCommonTree(altCommon)
	lfRes, err := maintenance.WriteLostFound(ctx, lfTgt, maintenance.DefaultLostFoundOptions())
	if err != nil || len(lfRes.Written) != 1 || lfRes.Written[0].ID != danglingBlob.ID() {
		t.Fatalf("WriteLostFound over overridden ForRepository = (%+v, %v), want dangling %s", lfRes, err, danglingBlob.ID())
	}
}
