package gitdir_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type failingRefReader struct {
	format object.Format
	err    error
}

func (r failingRefReader) Format() object.Format { return r.format }
func (r failingRefReader) Lookup(_ context.Context, _ reference.Name) (reference.Value, error) {
	return reference.Value{}, r.err
}

type failingFiletreeReader struct {
	filetree.Reader
	failPath string
	failErr  error
}

func (f *failingFiletreeReader) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	if path == f.failPath {
		return filetree.EntryInfo{}, f.failErr
	}
	return f.Reader.Lstat(ctx, path)
}

func (f *failingFiletreeReader) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if path == f.failPath {
		return nil, f.failErr
	}
	return f.Reader.ReadFile(ctx, path)
}

func (f *failingFiletreeReader) ReadDir(ctx context.Context, path string) ([]filetree.EntryInfo, error) {
	if path == f.failPath {
		return nil, f.failErr
	}
	return f.Reader.ReadDir(ctx, path)
}

func TestReadOperationStateIsolationUnavailableAndErrorTranslation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-location",
		"REQ-worktree-unavailable",
	)

	ctx := context.Background()

	// 1. DefaultOperationStateOptions and misuse panics.
	defOpts := gitdir.DefaultOperationStateOptions()
	if defOpts.Format != object.SHA1 {
		t.Fatalf("DefaultOperationStateOptions() = %+v, want Format=SHA1", defOpts)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from NewStateSource(nil, ...)")
			}
		}()
		_ = gitdir.NewStateSource(nil, nil, defOpts)
	}()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from ReadOperationState(nil, ...)")
			}
		}()
		_, _ = gitdir.ReadOperationState(nil, filetree.NewMem(filetree.MemOptions{}), nil, defOpts) //nolint:staticcheck // intentional nil-context check
	}()

	// 2. Nil tree, Format validation, and cancelled context precedence (Tree -> Format -> ctx.Err(), never falsely stamped as ErrStorageFailure).
	cctx, cancel := context.WithCancel(ctx)
	cancel()

	{
		_, err := gitdir.ReadOperationState(cctx, nil, nil, defOpts)
		var invErr *statefiles.InvalidOptionsError
		if !errors.Is(err, statefiles.ErrInvalidOptions) || !errors.As(err, &invErr) || invErr.Field != "Tree" || errors.Is(err, worktree.ErrStorageFailure) {
			t.Fatalf("ReadOperationState(cancelled, nil tree) = %v (%+v), want InvalidOptionsError{Field: \"Tree\"} ahead of ctx.Err()", err, invErr)
		}
	}

	if _, err := gitdir.ReadOperationState(cctx, filetree.NewMem(filetree.MemOptions{}), nil, defOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadOperationState(cancelled) = %v, want pure context.Canceled", err)
	}

	// Nil refs with explicit SHA1 succeeds cleanly.
	if sum, err := gitdir.ReadOperationState(ctx, filetree.NewMem(filetree.MemOptions{}), nil, defOpts); err != nil || sum.InProgress() {
		t.Fatalf("ReadOperationState(nil refs, SHA1) = (%+v, %v), want inactive summary without error", sum, err)
	}

	// Zero-value OperationStateOptions (FormatUnset) + nil refs, invalid Format, and Format vs refs.Format() mismatch report ErrInvalidOptions ahead of ctx.Err().
	{
		_, err := gitdir.ReadOperationState(cctx, filetree.NewMem(filetree.MemOptions{}), nil, gitdir.OperationStateOptions{})
		var invErr *statefiles.InvalidOptionsError
		if !errors.Is(err, statefiles.ErrInvalidOptions) || !errors.As(err, &invErr) || invErr.Field != "Format" || errors.Is(err, worktree.ErrStorageFailure) {
			t.Fatalf("ReadOperationState(unset format, nil refs) = %v (%+v), want InvalidOptionsError{Field: \"Format\"} ahead of ctx.Err()", err, invErr)
		}
	}
	_, err := gitdir.ReadOperationState(cctx, filetree.NewMem(filetree.MemOptions{}), nil, gitdir.OperationStateOptions{Format: object.Format(99)})
	if !errors.Is(err, statefiles.ErrInvalidOptions) || errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("ReadOperationState(invalid format) = %v, want statefiles.ErrInvalidOptions without ErrStorageFailure", err)
	}
	refs256, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	_, err = gitdir.ReadOperationState(cctx, filetree.NewMem(filetree.MemOptions{}), refs256, gitdir.OperationStateOptions{Format: object.SHA1})
	if !errors.Is(err, statefiles.ErrInvalidOptions) || errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("ReadOperationState(SHA1 vs SHA256 refs) = %v, want statefiles.ErrInvalidOptions ahead of ctx.Err()", err)
	}

	// 3. MemTree + SHA-1 and SHA-256 (including FormatUnset inferred from ReferenceStore),
	//    plus Unreachable worktree with nil Workspace reading OperationState (REQ-worktree-unavailable).
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		memTree := filetree.NewMem(filetree.MemOptions{})
		refStore, storeErr := refmem.New(format, refmem.DefaultOptions())
		if storeErr != nil {
			t.Fatalf("refmem.New: %v", storeErr)
		}
		mergeHeadID := sampleID(format, 0x11)
		ontoID := sampleID(format, 0x22)
		origID := sampleID(format, 0x33)
		cpID := sampleID(format, 0x44)
		branchName := reference.MustNewName("refs/heads/feature")

		writeMem := func(rel string, data string) {
			if err := memTree.PublishFile(ctx, rel, []byte(data), filetree.WriteOptions{CreateParents: true}); err != nil {
				t.Fatalf("PublishFile(%s): %v", rel, err)
			}
		}
		writeMem("MERGE_HEAD", mergeHeadID.String()+"\n")
		writeMem("MERGE_MODE", "no-ff")
		writeMem("MERGE_MSG", "Merge feature\n")
		writeMem("rebase-merge/head-name", branchName.String()+"\n")
		writeMem("rebase-merge/onto", ontoID.String()+"\n")
		writeMem("rebase-merge/orig-head", origID.String()+"\n")
		writeMem("rebase-merge/interactive", "")
		if err := reference.Apply(ctx, refStore,
			reference.Update{Name: reference.MustNewName("CHERRY_PICK_HEAD"), New: reference.SetDirect(cpID), NoDeref: true},
		); err != nil {
			t.Fatalf("reference.Apply(CHERRY_PICK_HEAD): %v", err)
		}

		// Infer Format from refStore via FormatUnset.
		src := gitdir.NewStateSource(memTree, refStore, gitdir.OperationStateOptions{})
		objs := newTestMemStore(format)
		wt, err := worktree.OpenWithOptions(objs, refStore, nil, nil, worktree.Options{
			ID:          "wt-unreach",
			Path:        "/nonexistent/missing-worktree",
			HeadRef:     reference.MustNewName("HEAD"),
			Unreachable: true,
			State:       src,
		})
		if err != nil {
			t.Fatalf("worktree.OpenWithOptions(%s): %v", format, err)
		}
		if wt.Reachable() || wt.Workspace() != nil {
			t.Fatalf("expected unreachable worktree with nil Workspace")
		}
		sum, err := wt.OperationState(ctx)
		if err != nil {
			t.Fatalf("wt.OperationState(%s): %v", format, err)
		}
		wantKinds := []worktree.OperationKind{
			worktree.OperationKind(statefiles.KindMerge),
			worktree.OperationKind(statefiles.KindRebase),
			worktree.OperationKind(statefiles.KindCherryPick),
		}
		if !sum.InProgress() || !sum.BlocksCheckout || !slices.Equal(sum.Kinds, wantKinds) {
			t.Fatalf("OperationSummary(%s) = %+v, want Kinds=%v BlocksCheckout=true", format, sum, wantKinds)
		}
		if !slices.Equal(sum.ProtectedRefs, []reference.Name{branchName}) {
			t.Fatalf("ProtectedRefs(%s) = %v, want [%s]", format, sum.ProtectedRefs, branchName)
		}
		wantRoots := object.NormalizeIDSet([]object.ID{mergeHeadID, ontoID, origID, cpID})
		if !slices.Equal(sum.ReachabilityRoots, wantRoots) {
			t.Fatalf("ReachabilityRoots(%s) = %v, want %v", format, sum.ReachabilityRoots, wantRoots)
		}
		details := sum.Native
		if details == nil || details.Merge == nil || !details.Merge.NoFF || details.Rebase == nil || !details.Rebase.Interactive {
			t.Fatalf("Native(%s) = %+v, want *statefiles.State with Merge+Rebase", format, details)
		}
	}

	// 4. OSTree linked-worktree isolation: <commonDir> vs <commonDir>/worktrees/<id> (REQ-merge-state-location).
	for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
		commonDir, wt1Dir, wt2Dir := initGitdirLayout(t, backend)
		refOpts := gitdir.DefaultReferenceOptions()
		refOpts.Backend = backend
		refOpts.Files = nativeFilesOptions()
		mainRefs, err := gitdir.OpenReferences(ctx, commonDir, object.SHA1, refOpts)
		if err != nil {
			t.Fatalf("OpenReferences(main, %s): %v", backend, err)
		}
		wt1Refs, err := mainRefs.OpenWorktree(ctx, wt1Dir, "wt1")
		if err != nil {
			t.Fatalf("OpenWorktree(wt1, %s): %v", backend, err)
		}
		wt2Refs, err := mainRefs.OpenWorktree(ctx, wt2Dir, "wt2")
		if err != nil {
			t.Fatalf("OpenWorktree(wt2, %s): %v", backend, err)
		}

		mainMergeID := sampleID(object.SHA1, 0xa1)
		wt1OntoID := sampleID(object.SHA1, 0xb2)
		wt1OrigID := sampleID(object.SHA1, 0xc3)
		wt1Branch := reference.MustNewName("refs/heads/wt1-topic")

		// Main worktree (<commonDir>) has an active merge; wt1 (<commonDir>/worktrees/wt1) has an active rebase; wt2 is clean.
		if err := os.WriteFile(filepath.Join(commonDir, "MERGE_HEAD"), []byte(mainMergeID.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wt1Dir, "rebase-merge"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt1Dir, "rebase-merge", "head-name"), []byte(wt1Branch.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt1Dir, "rebase-merge", "onto"), []byte(wt1OntoID.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt1Dir, "rebase-merge", "orig-head"), []byte(wt1OrigID.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		commonTree, err := filetree.OpenOS(commonDir, filetree.OSOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = commonTree.Close() }()
		wt1Tree, err := filetree.OpenOS(wt1Dir, filetree.OSOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = wt1Tree.Close() }()
		wt2Tree, err := filetree.OpenOS(wt2Dir, filetree.OSOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = wt2Tree.Close() }()

		mainSum, err := gitdir.ReadOperationState(ctx, commonTree, mainRefs, gitdir.OperationStateOptions{})
		if err != nil {
			t.Fatalf("mainSum(%s): %v", backend, err)
		}
		if !slices.Equal(mainSum.Kinds, []worktree.OperationKind{"merge"}) || !slices.Equal(mainSum.ReachabilityRoots, []object.ID{mainMergeID}) {
			t.Fatalf("mainSum(%s) leaked or mismatched: %+v", backend, mainSum)
		}

		wt1Sum, err := gitdir.ReadOperationState(ctx, wt1Tree, wt1Refs, gitdir.OperationStateOptions{})
		if err != nil {
			t.Fatalf("wt1Sum(%s): %v", backend, err)
		}
		if !slices.Equal(wt1Sum.Kinds, []worktree.OperationKind{"rebase"}) || !slices.Equal(wt1Sum.ProtectedRefs, []reference.Name{wt1Branch}) {
			t.Fatalf("wt1Sum(%s) leaked commonDir merge or mismatched: %+v", backend, wt1Sum)
		}

		wt2Sum, err := gitdir.ReadOperationState(ctx, wt2Tree, wt2Refs, gitdir.OperationStateOptions{})
		if err != nil {
			t.Fatalf("wt2Sum(%s): %v", backend, err)
		}
		if wt2Sum.InProgress() || wt2Sum.BlocksCheckout || len(wt2Sum.ProtectedRefs) != 0 || len(wt2Sum.ReachabilityRoots) != 0 {
			t.Fatalf("wt2Sum(%s) expected idle, got %+v", backend, wt2Sum)
		}
	}

	// 5. CorruptStateError, UnknownOperationError, and StorageFailureError dual-sentinel translation.
	corruptTree := filetree.NewMem(filetree.MemOptions{})
	_ = corruptTree.PublishFile(ctx, "MERGE_HEAD", []byte("not-a-valid-hex-oid\n"), filetree.WriteOptions{})
	_, err = gitdir.ReadOperationState(ctx, corruptTree, nil, defOpts)
	var wCorrupt *worktree.CorruptStateError
	if !errors.Is(err, worktree.ErrCorrupt) || !errors.Is(err, statefiles.ErrCorrupt) || !errors.As(err, &wCorrupt) {
		t.Fatalf("corrupt MERGE_HEAD err = %v, want worktree.ErrCorrupt + statefiles.ErrCorrupt", err)
	}
	if wCorrupt.Operation != "merge" || wCorrupt.Path != "MERGE_HEAD" {
		t.Fatalf("unexpected CorruptStateError fields: %+v", wCorrupt)
	}

	// Symlink at MERGE_HEAD exercises KindSymlink -> EntrySymlink -> CorruptStateError.
	symTree := filetree.NewMem(filetree.MemOptions{})
	_ = symTree.PutSymlink(ctx, "MERGE_HEAD", "refs/heads/main", true)
	_, err = gitdir.ReadOperationState(ctx, symTree, nil, defOpts)
	if !errors.Is(err, worktree.ErrCorrupt) || !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("symlink MERGE_HEAD err = %v, want worktree.ErrCorrupt + statefiles.ErrCorrupt", err)
	}

	unknownTree := filetree.NewMem(filetree.MemOptions{})
	_ = unknownTree.PublishFile(ctx, "rebase-apply/no-reapply-cherry-picks", nil, filetree.WriteOptions{CreateParents: true})
	_, err = gitdir.ReadOperationState(ctx, unknownTree, nil, defOpts)
	var wUnknown *worktree.UnknownOperationError
	if !errors.Is(err, worktree.ErrUnknownOperation) || !errors.Is(err, statefiles.ErrUnknownOperation) || !errors.As(err, &wUnknown) {
		t.Fatalf("unknown operation err = %v, want worktree.ErrUnknownOperation + statefiles.ErrUnknownOperation", err)
	}
	if wUnknown.Feature != "no-reapply-cherry-picks" || !slices.Equal(wUnknown.Paths, []string{"rebase-apply/no-reapply-cherry-picks"}) {
		t.Fatalf("unexpected UnknownOperationError fields: %+v", wUnknown)
	}

	boom := errors.New("disk I/O failure")
	ioTree := &failingFiletreeReader{
		Reader:   filetree.NewMem(filetree.MemOptions{}),
		failPath: "MERGE_HEAD",
		failErr:  boom,
	}
	_, err = gitdir.ReadOperationState(ctx, ioTree, nil, defOpts)
	if !errors.Is(err, worktree.ErrStorageFailure) || !errors.Is(err, statefiles.ErrStorageFailure) || !errors.Is(err, boom) {
		t.Fatalf("storage failure err = %v, want worktree.ErrStorageFailure + statefiles.ErrStorageFailure + cause", err)
	}

	// CHERRY_PICK_HEAD escaping tree root via "ref: ../evil\n" translates to worktree.ErrOutsideRoot + statefiles.ErrOutsideRoot + filetree.ErrOutsideRoot (never ErrStorageFailure).
	outsideTree := filetree.NewMem(filetree.MemOptions{})
	_ = outsideTree.PublishFile(ctx, "CHERRY_PICK_HEAD", []byte("ref: ../evil\n"), filetree.WriteOptions{})
	_, err = gitdir.ReadOperationState(ctx, outsideTree, nil, defOpts)
	var wsErr *worktree.WorkspaceError
	var ore *statefiles.OutsideRootError
	if !errors.Is(err, worktree.ErrOutsideRoot) || !errors.Is(err, statefiles.ErrOutsideRoot) || !errors.Is(err, filetree.ErrOutsideRoot) || !errors.As(err, &wsErr) || !errors.As(err, &ore) || wsErr.Path != "../evil" || ore.Path != "../evil" {
		t.Fatalf("outside-root CHERRY_PICK_HEAD err = %v, want worktree/statefiles/filetree ErrOutsideRoot at ../evil", err)
	}
	if errors.Is(err, worktree.ErrStorageFailure) || errors.Is(err, statefiles.ErrStorageFailure) {
		t.Fatalf("outside-root err falsely matched storage failure: %v", err)
	}

	// Non-storage reference errors (e.g. reference.ErrLockHeld, reference.ErrCapabilityUnavailable) pass through without false ErrStorageFailure.
	for _, refErr := range []error{reference.ErrLockHeld, reference.ErrCapabilityUnavailable} {
		_, err = gitdir.ReadOperationState(ctx, filetree.NewMem(filetree.MemOptions{}), failingRefReader{format: object.SHA1, err: refErr}, gitdir.OperationStateOptions{
			Format: object.SHA1,
		})
		if !errors.Is(err, refErr) {
			t.Fatalf("ReadOperationState(Refs=%v) = %v, want %v", refErr, err, refErr)
		}
		if errors.Is(err, worktree.ErrStorageFailure) || errors.Is(err, statefiles.ErrStorageFailure) {
			t.Fatalf("ReadOperationState(Refs=%v) falsely reported storage failure: %v", refErr, err)
		}
	}
}

func TestReadOperationStatePropertyRapid(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		hasMerge := rapid.Bool().Draw(rt, "hasMerge")
		hasRebase := rapid.Bool().Draw(rt, "hasRebase")
		hasCherryPick := rapid.Bool().Draw(rt, "hasCherryPick")
		hasBisect := rapid.Bool().Draw(rt, "hasBisect")

		tree := filetree.NewMem(filetree.MemOptions{})
		refs, storeErr2 := refmem.New(format, refmem.DefaultOptions())
		if storeErr2 != nil {
			rt.Fatalf("refmem.New: %v", storeErr2)
		}
		var expectedKinds []worktree.OperationKind
		var expectedProtected []reference.Name
		var expectedRoots []object.ID

		if hasMerge {
			mh := sampleID(format, rapid.ByteRange(1, 30).Draw(rt, "mergeByte"))
			_ = tree.PublishFile(ctx, "MERGE_HEAD", []byte(mh.String()+"\n"), filetree.WriteOptions{})
			expectedKinds = append(expectedKinds, "merge")
			expectedRoots = append(expectedRoots, mh)
		}
		if hasRebase {
			onto := sampleID(format, rapid.ByteRange(31, 60).Draw(rt, "ontoByte"))
			orig := sampleID(format, rapid.ByteRange(61, 90).Draw(rt, "origByte"))
			attached := rapid.Bool().Draw(rt, "attached")
			headLine := "detached HEAD\n"
			if attached {
				br := reference.MustNewName("refs/heads/rb-branch")
				headLine = br.String() + "\n"
				expectedProtected = append(expectedProtected, br)
			}
			_ = tree.PublishFile(ctx, "rebase-merge/head-name", []byte(headLine), filetree.WriteOptions{CreateParents: true})
			_ = tree.PublishFile(ctx, "rebase-merge/onto", []byte(onto.String()+"\n"), filetree.WriteOptions{CreateParents: true})
			_ = tree.PublishFile(ctx, "rebase-merge/orig-head", []byte(orig.String()+"\n"), filetree.WriteOptions{CreateParents: true})
			expectedKinds = append(expectedKinds, "rebase")
			expectedRoots = append(expectedRoots, onto, orig)
		}
		if hasCherryPick {
			cp := sampleID(format, rapid.ByteRange(91, 120).Draw(rt, "cpByte"))
			_ = reference.Apply(ctx, refs, reference.Update{
				Name:    reference.MustNewName("CHERRY_PICK_HEAD"),
				New:     reference.SetDirect(cp),
				NoDeref: true,
			})
			expectedKinds = append(expectedKinds, "cherry-pick")
			expectedRoots = append(expectedRoots, cp)
		}
		if hasBisect {
			bsBranch := reference.MustNewName("refs/heads/bisect-main")
			_ = tree.PublishFile(ctx, "BISECT_LOG", []byte("# git bisect log\n"), filetree.WriteOptions{})
			_ = tree.PublishFile(ctx, "BISECT_START", []byte("bisect-main\n"), filetree.WriteOptions{})
			expectedKinds = append(expectedKinds, "bisect")
			expectedProtected = append(expectedProtected, bsBranch)
		}

		slices.SortFunc(expectedProtected, reference.Compare)
		expectedProtected = slices.Compact(expectedProtected)
		expectedRoots = object.NormalizeIDSet(expectedRoots)
		wantBlocks := hasMerge || hasRebase || hasCherryPick

		sum, err := gitdir.ReadOperationState(ctx, tree, refs, gitdir.OperationStateOptions{})
		if err != nil {
			rt.Fatalf("ReadOperationState: %v", err)
		}
		if !slices.Equal(sum.Kinds, expectedKinds) {
			rt.Fatalf("Kinds = %v, want %v", sum.Kinds, expectedKinds)
		}
		if sum.BlocksCheckout != wantBlocks {
			rt.Fatalf("BlocksCheckout = %v, want %v", sum.BlocksCheckout, wantBlocks)
		}
		if !slices.Equal(sum.ProtectedRefs, expectedProtected) {
			rt.Fatalf("ProtectedRefs = %v, want %v", sum.ProtectedRefs, expectedProtected)
		}
		if !slices.Equal(sum.ReachabilityRoots, expectedRoots) {
			rt.Fatalf("ReachabilityRoots = %v, want %v", sum.ReachabilityRoots, expectedRoots)
		}
	})
}
