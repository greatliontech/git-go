package grep_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/grep"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func subjectPaths(subs []grep.Subject) []string {
	out := make([]string, len(subs))
	for i, s := range subs {
		out[i] = s.Path
	}
	return out
}

func TestEnumerateSubjectsTreesIndexWorkspaceAndSubmodules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-tree",
		"REQ-grep-index",
		"REQ-grep-tracked",
		"REQ-grep-file-selection",
		"REQ-grep-file-capabilities",
		"REQ-grep-raw",
		"REQ-grep-attributes",
		"REQ-grep-paths",
		"REQ-grep-submodules",
		"REQ-grep-submodule-scope",
		"REQ-grep-compatible-subjects",
		"REQ-grep-order",
		"REQ-grep-readonly",
	)
	ctx := context.Background()

	store := newMemObjectStore(object.SHA1)
	regBlob := store.putBlob(t, []byte("reg\n"))
	execBlob := store.putBlob(t, []byte("exec\n"))
	symBlob := store.putBlob(t, []byte("target"))
	subCommitID, _ := object.ParseID(object.SHA1, strings.Repeat("a", 40))

	subTree := store.putTree(t,
		treeEntrySpec{name: "inner.txt", mode: object.ModeRegular, target: regBlob},
	)
	rootTree := store.putTree(t,
		treeEntrySpec{name: "a.txt", mode: object.ModeRegular, target: regBlob},
		treeEntrySpec{name: "b.sh", mode: object.ModeExecutable, target: execBlob},
		treeEntrySpec{name: "link", mode: object.ModeSymlink, target: symBlob},
		treeEntrySpec{name: "sub", mode: object.ModeGitlink, id: subCommitID},
	)

	// 1. Tree source omits symlinks and gitlinks when RecurseSubmodules=false, and retains operand identity.
	treeOpts := grep.DefaultSourceOptions()
	treeOpts.Source = grep.Source{
		Kind: grep.SourceTree,
		Trees: []grep.TreeOperand{
			{Tree: rootTree, Name: "v1"},
			{Tree: subTree, Name: "v2"},
		},
	}
	subs, skipped, err := grep.EnumerateSubjects(ctx, treeOpts)
	if err != nil || len(skipped) != 0 {
		t.Fatalf("EnumerateSubjects(tree) = (%d, %v, %v)", len(subs), skipped, err)
	}
	if !slices.Equal(subjectPaths(subs), []string{"a.txt", "b.sh", "inner.txt"}) {
		t.Fatalf("unexpected tree subject paths: %v", subjectPaths(subs))
	}
	if subs[0].Source.OperandName != "v1" || subs[2].Source.OperandName != "v2" {
		t.Fatalf("operand identity lost: %+v / %+v", subs[0].Source, subs[2].Source)
	}

	// 2. Recursive submodules: available, inactive, and unavailable children + outer operand & full prefix retention.
	childBlob := store.putBlob(t, []byte("child\n"))
	childTree := store.putTree(t,
		treeEntrySpec{name: "mod.txt", mode: object.ModeRegular, target: childBlob},
	)
	inactID, _ := object.ParseID(object.SHA1, strings.Repeat("b", 40))
	unavailID, _ := object.ParseID(object.SHA1, strings.Repeat("c", 40))
	multiSubTree := store.putTree(t,
		treeEntrySpec{name: "active", mode: object.ModeGitlink, id: subCommitID},
		treeEntrySpec{name: "inactive", mode: object.ModeGitlink, id: inactID},
		treeEntrySpec{name: "unpopulated", mode: object.ModeGitlink, id: unavailID},
	)
	subOpts := grep.DefaultSourceOptions()
	subOpts.Source = grep.Source{
		Kind:  grep.SourceTree,
		Trees: []grep.TreeOperand{{Tree: multiSubTree, Name: "HEAD"}},
	}
	subOpts.RecurseSubmodules = true
	childAttrs := attr.ReaderFunc(func(_ context.Context, _ string, _ []string) ([]attr.State, error) {
		return nil, nil
	})
	childProfiles := content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.DefaultProfile(), nil
	})
	subOpts.Submodules = grep.SubmoduleResolverFunc(func(_ context.Context, req grep.SubmoduleRequest) (grep.SubmoduleTarget, error) {
		if req.ParentTree == nil || req.ParentTree.ID() != multiSubTree.ID() {
			t.Errorf("expected ParentTree=%s on SubmoduleRequest, got %v", multiSubTree.ID(), req.ParentTree)
		}
		switch req.Path {
		case "active":
			return grep.SubmoduleTarget{
				Status: grep.SubmoduleAvailable,
				Source: grep.Source{
					Kind:  grep.SourceTree,
					Trees: []grep.TreeOperand{{Tree: childTree, Name: "ignored-inner"}},
				},
				Attrs:           childAttrs,
				ProfileResolver: childProfiles,
			}, nil
		case "inactive":
			return grep.SubmoduleTarget{Status: grep.SubmoduleInactive, Reason: "not active"}, nil
		default:
			return grep.SubmoduleTarget{Status: grep.SubmoduleUnavailable, Reason: "not cloned"}, nil
		}
	})
	recSubs, recSkipped, err := grep.EnumerateSubjects(ctx, subOpts)
	if err != nil {
		t.Fatalf("EnumerateSubjects(submodules): %v", err)
	}
	if len(recSubs) != 1 || recSubs[0].Path != "active/mod.txt" || recSubs[0].Source.OperandName != "HEAD" || recSubs[0].Source.SubmodulePath != "active" {
		t.Fatalf("unexpected recursive submodule subject: %+v", recSubs)
	}
	if recSubs[0].Attrs == nil || recSubs[0].ProfileResolver == nil {
		t.Fatalf("expected exported per-container Attrs and ProfileResolver on Subject: %+v", recSubs[0])
	}
	if len(recSkipped) != 2 || recSkipped[0].Status != grep.SubmoduleInactive || recSkipped[1].Status != grep.SubmoduleUnavailable {
		t.Fatalf("unexpected skipped submodules: %+v", recSkipped)
	}

	// Required available child resolver error propagates as ReadError wrapping underlying cause.
	subCause := errors.New("corrupt child odb")
	subOpts.Submodules = grep.SubmoduleResolverFunc(func(_ context.Context, _ grep.SubmoduleRequest) (grep.SubmoduleTarget, error) {
		return grep.SubmoduleTarget{}, subCause
	})
	var subReadErr *grep.ReadError
	if _, _, err := grep.EnumerateSubjects(ctx, subOpts); !errors.Is(err, subCause) || !errors.As(err, &subReadErr) {
		t.Fatalf("failing submodule resolver = %v, want ReadError wrapping cause", err)
	}

	// Invalid SubmoduleTarget answer (SubmoduleAvailable with missing Source) fails as ErrInvalidOptions!
	subOpts.Submodules = grep.SubmoduleResolverFunc(func(_ context.Context, _ grep.SubmoduleRequest) (grep.SubmoduleTarget, error) {
		return grep.SubmoduleTarget{Status: grep.SubmoduleAvailable}, nil
	})
	if _, _, err := grep.EnumerateSubjects(ctx, subOpts); !errors.Is(err, grep.ErrInvalidOptions) {
		t.Fatalf("malformed SubmoduleTarget = %v, want ErrInvalidOptions", err)
	}

	// 3. Cached index source: includes stage-0 SkipWorktree, omits IntentToAdd, unmerged stages 1..3, symlinks, and gitlinks.
	idx := index.New(object.SHA1)
	_ = idx.SetVersion(3)
	cachedBlob := store.putBlob(t, []byte("STORED\n"))
	skipBlob := store.putBlob(t, []byte("SKIPPED_STORED\n"))
	_ = idx.Set(index.Entry{Path: "assumed.txt", Mode: object.ModeRegular, ID: cachedBlob.ID(), Stage: index.StageMerged, Flags: index.Flags{AssumeValid: true}})
	_ = idx.Set(index.Entry{Path: "conflict.txt", Mode: object.ModeRegular, ID: cachedBlob.ID(), Stage: index.StageOurs})
	_ = idx.Set(index.Entry{Path: "conflict.txt", Mode: object.ModeRegular, ID: cachedBlob.ID(), Stage: index.StageTheirs})
	_ = idx.Set(index.Entry{Path: "ita.txt", Mode: object.ModeRegular, ID: cachedBlob.ID(), Stage: index.StageMerged, Flags: index.Flags{IntentToAdd: true}})
	_ = idx.Set(index.Entry{Path: "missing.txt", Mode: object.ModeRegular, ID: cachedBlob.ID(), Stage: index.StageMerged})
	_ = idx.Set(index.Entry{Path: "skip.txt", Mode: object.ModeRegular, ID: skipBlob.ID(), Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}})
	_ = idx.Set(index.Entry{Path: "sym", Mode: object.ModeSymlink, ID: symBlob.ID(), Stage: index.StageMerged})
	_ = idx.Set(index.Entry{Path: "tracked.txt", Mode: object.ModeRegular, ID: cachedBlob.ID(), Stage: index.StageMerged})

	idxOpts := grep.DefaultSourceOptions()
	idxOpts.Source = grep.Source{
		Kind:         grep.SourceIndex,
		Index:        index.NewReader(idx),
		ObjectReader: store,
	}
	idxSubs, _, err := grep.EnumerateSubjects(ctx, idxOpts)
	if err != nil {
		t.Fatalf("EnumerateSubjects(index): %v", err)
	}
	if !slices.Equal(subjectPaths(idxSubs), []string{"assumed.txt", "missing.txt", "skip.txt", "tracked.txt"}) {
		t.Fatalf("unexpected cached index paths: %v", subjectPaths(idxSubs))
	}

	// 4. Tracked worktree source:
	// - omits SkipWorktree ("skip.txt")
	// - reads cached stage-0 blob for AssumeValid ("assumed.txt") even when workspace file differs!
	// - visits unmerged "conflict.txt" ONCE and reads workspace bytes!
	// - visits IntentToAdd "ita.txt" and reads workspace bytes!
	// - omits missing "missing.txt" and symlink-replaced tracked entries without substituting index bytes!
	ws := newMemWorkspace(t, map[string]string{
		"assumed.txt":        "DISK_DIFFERENT\n",
		"conflict.txt":       "CONFLICT_WORK\n",
		"ita.txt":            "ITA_WORK\n",
		"tracked.txt":        "WORK\n",
		"untracked.txt":      "UNTRACKED\n",
		"ignored.log":        "IGNORED\n",
		"embedded/.git/HEAD": "ref: refs/heads/main\n",
		"embedded/inside.go": "EMBEDDED\n",
	})
	_ = ws.PutSymlink(ctx, "sym", "tracked.txt", true)

	wtOpts := grep.DefaultSourceOptions()
	wtOpts.Source = grep.Source{
		Kind:         grep.SourceWorktree,
		Workspace:    ws,
		Index:        index.NewReader(idx),
		ObjectReader: store,
		Ignore: worktree.IgnoreFunc(func(_ context.Context, path string, _ bool) (bool, error) {
			return strings.HasSuffix(path, ".log"), nil
		}),
	}
	wtSubs, _, err := grep.EnumerateSubjects(ctx, wtOpts)
	if err != nil {
		t.Fatalf("EnumerateSubjects(tracked): %v", err)
	}
	if !slices.Equal(subjectPaths(wtSubs), []string{"assumed.txt", "conflict.txt", "ita.txt", "tracked.txt"}) {
		t.Fatalf("unexpected tracked worktree paths: %v", subjectPaths(wtSubs))
	}
	assumedRaw, err := wtSubs[0].ReadRaw(ctx, -1)
	if err != nil || string(assumedRaw) != "STORED\n" {
		t.Fatalf("AssumeValid read = (%q, %v), want cached 'STORED\\n'", assumedRaw, err)
	}
	trackedRaw, err := wtSubs[3].ReadRaw(ctx, -1)
	if err != nil || string(trackedRaw) != "WORK\n" {
		t.Fatalf("tracked read = (%q, %v), want 'WORK\\n'", trackedRaw, err)
	}

	// 5. Untracked=true combines tracked + untracked without duplicates, excludes ignored unless NoExcludeStandard,
	// and skips embedded git repositories ("embedded/.git").
	wtUntracked := wtOpts
	wtUntracked.Untracked = true
	uSubs, _, err := grep.EnumerateSubjects(ctx, wtUntracked)
	if err != nil {
		t.Fatalf("EnumerateSubjects(untracked): %v", err)
	}
	if !slices.Equal(subjectPaths(uSubs), []string{"assumed.txt", "conflict.txt", "ita.txt", "tracked.txt", "untracked.txt"}) {
		t.Fatalf("unexpected untracked paths: %v", subjectPaths(uSubs))
	}

	wtNoExclude := wtUntracked
	wtNoExclude.Ignore = grep.IgnoreNone
	uAllSubs, _, err := grep.EnumerateSubjects(ctx, wtNoExclude)
	if err != nil {
		t.Fatalf("EnumerateSubjects(untracked + IgnoreNone): %v", err)
	}
	if !slices.Equal(subjectPaths(uAllSubs), []string{"assumed.txt", "conflict.txt", "ignored.log", "ita.txt", "tracked.txt", "untracked.txt"}) {
		t.Fatalf("unexpected IgnoreNone paths: %v", subjectPaths(uAllSubs))
	}

	// Nil Index fails upfront ahead of cancelled ctx; AssumeValid or sparse-directory entries without ObjectReader fail with ErrInvalidOptions when ReadIndex runs before walking.
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	wtNilIdx := wtOpts
	wtNilIdx.Source.Index = nil
	if _, _, err := grep.EnumerateSubjects(cancCtx, wtNilIdx); !errors.Is(err, grep.ErrInvalidOptions) {
		t.Fatalf("nil Index on cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	wtMissingReader := wtOpts
	wtMissingReader.Source.ObjectReader = nil
	if _, _, err := grep.EnumerateSubjects(ctx, wtMissingReader); !errors.Is(err, grep.ErrInvalidOptions) {
		t.Fatalf("AssumeValid without ObjectReader = %v, want ErrInvalidOptions", err)
	}

	// Sparse-directory index + Untracked=true expands 040000 tree entry before building seenIndex!
	sparseSubTree := store.putTree(t, treeEntrySpec{name: "tracked_in_sparse.txt", mode: object.ModeRegular, target: cachedBlob})
	sparseIdx, err := index.NewFromOrderedEntries(object.SHA1, 3, []index.Entry{{
		Path:  "sdir/",
		Mode:  object.ModeDir,
		ID:    sparseSubTree.ID(),
		Stage: index.StageMerged,
		Flags: index.Flags{SkipWorktree: true},
	}}, true, nil)
	if err != nil {
		t.Fatalf("NewFromOrderedEntries(sparse): %v", err)
	}
	sparseWS := newMemWorkspace(t, map[string]string{
		"sdir/tracked_in_sparse.txt": "ON_DISK_SPARSE\n",
		"sdir/truly_untracked.txt":   "UNTRACKED_IN_SPARSE\n",
	})
	sparseMissingReader := grep.DefaultSourceOptions()
	sparseMissingReader.Source = grep.Source{Kind: grep.SourceWorktree, Workspace: sparseWS, Index: index.NewReader(sparseIdx)}
	if _, _, err := grep.EnumerateSubjects(ctx, sparseMissingReader); !errors.Is(err, grep.ErrInvalidOptions) {
		t.Fatalf("sparse index without ObjectReader = %v, want ErrInvalidOptions", err)
	}
	sparseOpts := sparseMissingReader
	sparseOpts.Source.ObjectReader = store
	sparseOpts.Untracked = true
	sparseSubs, _, err := grep.EnumerateSubjects(ctx, sparseOpts)
	if err != nil {
		t.Fatalf("EnumerateSubjects(sparse + untracked): %v", err)
	}
	// sdir/tracked_in_sparse.txt has SkipWorktree=true on its expanded entry AND is in seenIndex, so ONLY sdir/truly_untracked.txt is enumerated!
	if !slices.Equal(subjectPaths(sparseSubs), []string{"sdir/truly_untracked.txt"}) {
		t.Fatalf("sparse + untracked falsely treated sparse tracked file as untracked: %v", subjectPaths(sparseSubs))
	}

	// 6. SourceNoIndex: lists all regular files (descending into "embedded/" while still skipping ".git"),
	// applies Ignore ONLY when Ignore==IgnoreStandard, and disables RecurseSubmodules rather than failing.
	noIdxOpts := grep.DefaultSourceOptions()
	noIdxOpts.Source = grep.Source{
		Kind:      grep.SourceNoIndex,
		Workspace: ws,
		Ignore:    wtOpts.Source.Ignore,
	}
	noIdxOpts.RecurseSubmodules = true // disabled automatically for SourceNoIndex (REQ-grep-options)
	noIdxAll, _, err := grep.EnumerateSubjects(ctx, noIdxOpts)
	if err != nil {
		t.Fatalf("EnumerateSubjects(no-index): %v", err)
	}
	if !slices.Equal(subjectPaths(noIdxAll), []string{"assumed.txt", "conflict.txt", "embedded/inside.go", "ignored.log", "ita.txt", "tracked.txt", "untracked.txt"}) {
		t.Fatalf("unexpected no-index paths: %v", subjectPaths(noIdxAll))
	}

	noIdxExcl := noIdxOpts
	noIdxExcl.Ignore = grep.IgnoreStandard
	noIdxFiltered, _, err := grep.EnumerateSubjects(ctx, noIdxExcl)
	if err != nil {
		t.Fatalf("EnumerateSubjects(no-index + IgnoreStandard): %v", err)
	}
	if slices.Contains(subjectPaths(noIdxFiltered), "ignored.log") {
		t.Fatalf("IgnoreStandard failed to exclude ignored.log: %v", subjectPaths(noIdxFiltered))
	}

	// 7. SubtreePrefix & attribute pathspec uses supplied Attrs, rejects SubtreePrefix="/",
	// and composes SubtreePrefix when Pathspec has only exclude items!
	treeWithGitattrs := store.putTree(t,
		treeEntrySpec{name: ".gitattributes", mode: object.ModeRegular, target: store.putBlob(t, []byte("*.txt label=fromtree\n"))},
		treeEntrySpec{name: "pkg", mode: object.ModeDir, target: store.putTree(t,
			treeEntrySpec{name: "in.txt", mode: object.ModeRegular, target: regBlob},
			treeEntrySpec{name: "skip.bak", mode: object.ModeRegular, target: regBlob},
		)},
		treeEntrySpec{name: "top.txt", mode: object.ModeRegular, target: regBlob},
	)
	psAttr, err := pathspec.New(pathspec.Spec{
		Items: []pathspec.ItemSpec{{
			Path:  "*.txt",
			Attrs: []pathspec.AttrPredicate{{Name: "label", Mode: attr.Value, Value: "supplied"}},
		}},
	})
	if err != nil {
		t.Fatalf("pathspec.New: %v", err)
	}
	attrSrcOpts := grep.DefaultSourceOptions()
	attrSrcOpts.Source = grep.Source{
		Kind:  grep.SourceTree,
		Trees: []grep.TreeOperand{{Tree: treeWithGitattrs, Name: "HEAD"}},
	}
	attrSrcOpts.SubtreePrefix = "pkg"
	attrSrcOpts.Pathspec = opt.Of(psAttr)
	attrSrcOpts.Attrs = attr.ReaderFunc(func(_ context.Context, path string, _ []string) ([]attr.State, error) {
		if path == "pkg/in.txt" {
			return []attr.State{attr.ValueState("supplied")}, nil
		}
		return []attr.State{attr.UnspecifiedState()}, nil
	})
	attrSubs, _, err := grep.EnumerateSubjects(ctx, attrSrcOpts)
	if err != nil || len(attrSubs) != 1 || attrSubs[0].Path != "pkg/in.txt" || attrSubs[0].SubtreePath != "in.txt" {
		t.Fatalf("attribute + SubtreePrefix subjects = (%+v, %v)", attrSubs, err)
	}

	// Exclude-only Pathspec + SubtreePrefix scopes candidates to SubtreePrefix ("pkg/").
	psExclOnly, err := pathspec.New(pathspec.Spec{
		Items: []pathspec.ItemSpec{{Path: "*.bak", Exclude: true}},
	})
	if err != nil {
		t.Fatalf("pathspec.New(exclude-only): %v", err)
	}
	exclPrefixOpts := grep.DefaultSourceOptions()
	exclPrefixOpts.Source = attrSrcOpts.Source
	exclPrefixOpts.SubtreePrefix = "pkg"
	exclPrefixOpts.Pathspec = opt.Of(psExclOnly)
	exclSubs, _, err := grep.EnumerateSubjects(ctx, exclPrefixOpts)
	if err != nil || !slices.Equal(subjectPaths(exclSubs), []string{"pkg/in.txt"}) {
		t.Fatalf("exclude-only Pathspec + SubtreePrefix = (%v, %v), want [pkg/in.txt]", subjectPaths(exclSubs), err)
	}

	// Leading-slash SubtreePrefix "/" must fail with ErrInvalidOptions.
	badSlashOpts := exclPrefixOpts
	badSlashOpts.SubtreePrefix = "/"
	if _, _, err := grep.EnumerateSubjects(cancCtx, badSlashOpts); !errors.Is(err, grep.ErrInvalidOptions) {
		t.Fatalf("SubtreePrefix='/' = %v, want ErrInvalidOptions", err)
	}

	// Conflicting non-empty Pathspec.Prefix vs SubtreePrefix fails with ErrInvalidOptions.
	psConflict, err := pathspec.New(pathspec.Spec{
		Prefix: "other",
		Items:  []pathspec.ItemSpec{{Path: "skip.txt", Exclude: true}},
	})
	if err != nil {
		t.Fatalf("pathspec.New(conflict): %v", err)
	}
	conflictOpts := exclPrefixOpts
	conflictOpts.Pathspec = opt.Of(psConflict)
	if _, _, err := grep.EnumerateSubjects(cancCtx, conflictOpts); !errors.Is(err, grep.ErrInvalidOptions) {
		t.Fatalf("conflicting Pathspec.Prefix + SubtreePrefix = %v, want ErrInvalidOptions", err)
	}

	// Exclude-only Pathspec with EmptyScope: ScopePrefix and empty Prefix still scopes to SubtreePrefix!
	psEmptyPrefixScope, err := pathspec.New(pathspec.Spec{
		EmptyScope: pathspec.ScopePrefix,
		Items:      []pathspec.ItemSpec{{Path: "pkg/skip.bak", Exclude: true}},
	})
	if err != nil {
		t.Fatalf("pathspec.New(ScopePrefix empty Prefix): %v", err)
	}
	scopePrefixOpts := exclPrefixOpts
	scopePrefixOpts.Pathspec = opt.Of(psEmptyPrefixScope)
	scopePrefixSubs, _, err := grep.EnumerateSubjects(ctx, scopePrefixOpts)
	if err != nil || !slices.Equal(subjectPaths(scopePrefixSubs), []string{"pkg/in.txt"}) {
		t.Fatalf("ScopePrefix empty-Prefix + SubtreePrefix = (%v, %v), want [pkg/in.txt]", subjectPaths(scopePrefixSubs), err)
	}

	// SourceWorktree with Untracked: true skips recorded ModeGitlink directories lacking .git
	// and propagates ignored-ancestor status beneath directories with tracked descendants!
	wtIdx := index.New(object.SHA1)
	_ = wtIdx.Set(index.Entry{Path: "build/tracked.txt", Mode: object.ModeRegular, ID: regBlob.ID(), Stage: index.StageMerged})
	_ = wtIdx.Set(index.Entry{Path: "sub", Mode: object.ModeGitlink, ID: subCommitID, Stage: index.StageMerged})
	wtWS := newMemWorkspace(t, map[string]string{
		"build/tracked.txt":   "tracked\n",
		"build/untracked.o":   "ignored-via-dir\n",
		"sub/stray_child.txt": "inside-unpopulated-gitlink\n",
		"visible.txt":         "untracked-ok\n",
	})
	wtUntrackedOpts := grep.DefaultSourceOptions()
	wtUntrackedOpts.Source = grep.Source{
		Kind:         grep.SourceWorktree,
		Workspace:    wtWS,
		Index:        index.NewReader(wtIdx),
		ObjectReader: store,
		Ignore: worktree.IgnoreFunc(func(_ context.Context, path string, isDir bool) (bool, error) {
			return isDir && path == "build", nil
		}),
	}
	wtUntrackedOpts.Untracked = true
	wtUntrackedSubs, _, err := grep.EnumerateSubjects(ctx, wtUntrackedOpts)
	if err != nil || !slices.Equal(subjectPaths(wtUntrackedSubs), []string{"build/tracked.txt", "visible.txt"}) {
		t.Fatalf("Untracked gitlink/ancestor-ignore subjects = (%v, %v), want [build/tracked.txt visible.txt]", subjectPaths(wtUntrackedSubs), err)
	}
}

func TestUntrackedOrderAndDedupRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		store := newMemObjectStore(object.SHA1)
		b := store.putBlob(rt, []byte("x\n"))
		idx := index.New(object.SHA1)

		trackedNames := rapid.SliceOfDistinct(rapid.SampledFrom([]string{"a.txt", "b/c.txt", "d.txt", "m/n.txt"}), func(s string) string { return s }).Draw(rt, "tracked")
		diskNames := rapid.SliceOfDistinct(rapid.SampledFrom([]string{"a.txt", "b/c.txt", "c.txt", "e/f.txt", "z.txt"}), func(s string) string { return s }).Draw(rt, "disk")

		files := make(map[string]string, len(diskNames))
		for _, p := range diskNames {
			files[p] = "disk\n"
		}
		for _, p := range trackedNames {
			_ = idx.Set(index.Entry{Path: p, Mode: object.ModeRegular, ID: b.ID(), Stage: index.StageMerged})
		}
		ws := newMemWorkspace(rt, files)

		opts := grep.DefaultSourceOptions()
		opts.Source = grep.Source{
			Kind:         grep.SourceWorktree,
			Workspace:    ws,
			Index:        index.NewReader(idx),
			ObjectReader: store,
		}
		opts.Untracked = true

		subs, _, err := grep.EnumerateSubjects(ctx, opts)
		if err != nil {
			rt.Fatalf("EnumerateSubjects: %v", err)
		}
		paths := subjectPaths(subs)
		if !slices.IsSorted(paths) {
			rt.Fatalf("paths not in ascending byte order: %v", paths)
		}
		for i := 1; i < len(paths); i++ {
			if paths[i-1] == paths[i] {
				rt.Fatalf("duplicate path %q in %v", paths[i], paths)
			}
		}
	})
}

type countingIndexReader struct {
	snap  index.Snapshot
	err   error
	calls int
}

func (r *countingIndexReader) Format() object.Format { return object.SHA1 }

func (r *countingIndexReader) ReadIndex(_ context.Context) (index.Snapshot, error) {
	r.calls++
	return r.snap, r.err
}

func TestSourceCustomIndexReaderAndStore(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-grep-inputs", "REQ-grep-index", "REQ-grep-tracked")
	ctx := context.Background()

	store := newMemObjectStore(object.SHA1)
	b := store.putBlob(t, []byte("hello world\n"))
	ws := newMemWorkspace(t, map[string]string{
		"a.txt":     "hello world\n",
		"extra.txt": "extra line\n",
	})

	// 1. ValidateOptions is strictly I/O-free (zero ReadIndex calls!).
	boom := errors.New("index I/O boom")
	failReader := &countingIndexReader{err: boom}
	valOpts := grep.DefaultOptions()
	valOpts.Source = grep.Source{
		Kind:      grep.SourceWorktree,
		Workspace: ws,
		Index:     failReader,
	}
	valOpts.Expr = grep.Atom{Pattern: "hello"}
	if err := grep.ValidateOptions(valOpts); err != nil {
		t.Fatalf("ValidateOptions failed: %v", err)
	}
	if failReader.calls != 0 {
		t.Fatalf("ValidateOptions performed I/O: ReadIndex calls = %d, want 0", failReader.calls)
	}

	// ReadIndex error during enumeration/search wraps as *ReadError:
	_, err := grep.Search(ctx, valOpts)
	var readErr *grep.ReadError
	if !errors.As(err, &readErr) || !errors.Is(err, boom) {
		t.Fatalf("Search on failing index.Reader = %v, want *ReadError wrapping boom", err)
	}

	// 2. Absent snapshot (!snap.Present) treats index as empty:
	emptyStore, storeErr := idxmem.New(object.SHA1, idxmem.Options{})
	if storeErr != nil {
		t.Fatalf("idxmem.New: %v", storeErr)
	}
	emptyOpts := grep.DefaultSourceOptions()
	emptyOpts.Source = grep.Source{
		Kind:      grep.SourceWorktree,
		Workspace: ws,
		Index:     emptyStore,
	}
	emptyOpts.Untracked = true
	emptySubs, _, err := grep.EnumerateSubjects(ctx, emptyOpts)
	if err != nil || !slices.Equal(subjectPaths(emptySubs), []string{"a.txt", "extra.txt"}) {
		t.Fatalf("absent index store + Untracked = (%v, %v), want [a.txt extra.txt]", subjectPaths(emptySubs), err)
	}

	// 3. Populated idxmem.Store & countingIndexReader verify walkWorktreeCombined reads index ONCE:
	idx := index.New(object.SHA1)
	_ = idx.Set(index.Entry{Path: "a.txt", Mode: object.ModeRegular, ID: b.ID(), Stage: index.StageMerged})
	snap0, _ := emptyStore.ReadIndex(ctx)
	_, _ = emptyStore.ReplaceIndex(ctx, snap0, idx)

	countReader := &countingIndexReader{snap: index.Snapshot{Index: idx, Present: true}}
	combOpts := grep.DefaultSourceOptions()
	combOpts.Source = grep.Source{
		Kind:      grep.SourceWorktree,
		Workspace: ws,
		Index:     countReader,
	}
	combOpts.Untracked = true
	combSubs, _, err := grep.EnumerateSubjects(ctx, combOpts)
	if err != nil || countReader.calls != 1 || !slices.Equal(subjectPaths(combSubs), []string{"a.txt", "extra.txt"}) {
		t.Fatalf("walkWorktreeCombined: calls=%d paths=%v err=%v", countReader.calls, subjectPaths(combSubs), err)
	}
}

func TestEnumerateSubjectsSelectorPruningMaxDepthAndMutualExclusion(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-grep-options", "REQ-grep-precedence", "REQ-grep-paths", "REQ-grep-depth", "REQ-grep-submodules")
	ctx := context.Background()

	store := newMemObjectStore(object.SHA1)
	bRoot := store.putBlob(t, []byte("hit root\n"))
	bKeep := store.putBlob(t, []byte("hit keep\n"))
	bDeep := store.putBlob(t, []byte("hit deep\n"))
	bSkip := store.putBlob(t, []byte("hit skip\n"))
	bSub := store.putBlob(t, []byte("hit sub\n"))

	nestedTr := store.putTree(t, treeEntrySpec{name: "deep.txt", mode: object.ModeRegular, target: bDeep})
	keepDirTr := store.putTree(t,
		treeEntrySpec{name: "keep.txt", mode: object.ModeRegular, target: bKeep},
		treeEntrySpec{name: "nested", mode: object.ModeDir, target: nestedTr},
	)
	skipDirTr := store.putTree(t, treeEntrySpec{name: "skip.txt", mode: object.ModeRegular, target: bSkip})
	subRootTr := store.putTree(t, treeEntrySpec{name: "sub.txt", mode: object.ModeRegular, target: bSub})
	subCommitID := bSub.ID()
	rootTr := store.putTree(t,
		treeEntrySpec{name: "keep", mode: object.ModeDir, target: keepDirTr},
		treeEntrySpec{name: "pruned-sub", mode: object.ModeGitlink, id: subCommitID},
		treeEntrySpec{name: "root.txt", mode: object.ModeRegular, target: bRoot},
		treeEntrySpec{name: "skip", mode: object.ModeDir, target: skipDirTr},
		treeEntrySpec{name: "sub", mode: object.ModeGitlink, id: subCommitID},
	)

	// 1. Mutual exclusion between non-nil Selector and non-nil Pathspec fails BEFORE ctx.Err(),
	//    while typed-nil tree.SelectorFunc(nil) is treated as unset.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	psAll, err := pathspec.New(pathspec.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	mutualOpts := grep.DefaultSourceOptions()
	mutualOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: rootTr}}}
	mutualOpts.Pathspec = opt.Of(psAll)
	mutualOpts.Selector = diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{Select: in.Path == "root.txt"}, nil
	})
	if _, _, err := grep.EnumerateSubjects(canceledCtx, mutualOpts); !errors.Is(err, grep.ErrInvalidOptions) {
		t.Fatalf("EnumerateSubjects(Selector + Pathspec) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
	nilFnOpts := grep.DefaultSourceOptions()
	nilFnOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: rootTr}}}
	nilFnOpts.Selector = diff.SelectorFunc(nil)
	nilFnOpts.Pathspec = opt.Of(psAll)
	if subs, _, err := grep.EnumerateSubjects(ctx, nilFnOpts); err != nil || len(subs) != 4 {
		t.Fatalf("EnumerateSubjects(SelectorFunc(nil) + Pathspec) = (%v, %v), want 4 files", subjectPaths(subs), err)
	}

	// 2. SourceTree + RecurseSubmodules:
	//    - Plain file-predicate SelectorFunc (DescendantsUnknown == 0) traverses directories and "sub" submodule!
	//    - Returning DescendantsExclude prunes "skip" directory and "pruned-sub" submodule without invoking SubmoduleResolver!
	var resolvedSubs []string
	subRes := grep.SubmoduleResolverFunc(func(_ context.Context, req grep.SubmoduleRequest) (grep.SubmoduleTarget, error) {
		resolvedSubs = append(resolvedSubs, req.Path)
		return grep.SubmoduleTarget{
			Status: grep.SubmoduleAvailable,
			Source: grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: subRootTr}}},
		}, nil
	})
	pruningSel := diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		if in.Kind == diff.SubjectDirectory && (in.Path == "skip" || in.Path == "pruned-sub") {
			return diff.Selection{Descendants: diff.DescendantsExclude}, nil
		}
		return diff.Selection{Select: strings.HasSuffix(in.Path, ".txt") && in.Path != "root.txt"}, nil
	})
	treeOpts := grep.DefaultSourceOptions()
	treeOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: rootTr, Name: "HEAD"}}}
	treeOpts.RecurseSubmodules = true
	treeOpts.Submodules = subRes
	treeOpts.Selector = pruningSel
	treeSubs, _, err := grep.EnumerateSubjects(ctx, treeOpts)
	if err != nil {
		t.Fatalf("EnumerateSubjects(SourceTree + Selector): %v", err)
	}
	if !slices.Equal(subjectPaths(treeSubs), []string{"keep/keep.txt", "keep/nested/deep.txt", "sub/sub.txt"}) {
		t.Fatalf("SourceTree Selector paths = %v", subjectPaths(treeSubs))
	}
	if !slices.Equal(resolvedSubs, []string{"sub"}) {
		t.Fatalf("expected pruned-sub skipped before SubmoduleResolver, resolvedSubs = %v", resolvedSubs)
	}

	// 3. Selector + MaxDepth (root and DepthAnchorProvider):
	depth0Opts := grep.DefaultSourceOptions()
	depth0Opts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: rootTr}}}
	depth0Opts.MaxDepth = 0
	depth0Opts.Selector = diff.SelectorFunc(func(_ context.Context, _ diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{Select: true}, nil
	})
	d0Subs, _, err := grep.EnumerateSubjects(ctx, depth0Opts)
	if err != nil || !slices.Equal(subjectPaths(d0Subs), []string{"root.txt"}) {
		t.Fatalf("Selector + MaxDepth=0 = (%v, %v), want [root.txt]", subjectPaths(d0Subs), err)
	}

	psKeep, err := pathspec.New(pathspec.Spec{Prefix: "keep", EmptyScope: pathspec.ScopePrefix})
	if err != nil {
		t.Fatal(err)
	}
	anchorOpts := grep.DefaultSourceOptions()
	anchorOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: rootTr}}}
	anchorOpts.MaxDepth = 0
	anchorOpts.Selector = psKeep.Selector()
	anchorSubs, _, err := grep.EnumerateSubjects(ctx, anchorOpts)
	if err != nil || !slices.Equal(subjectPaths(anchorSubs), []string{"keep/keep.txt"}) {
		t.Fatalf("DepthAnchorProvider Selector + MaxDepth=0 = (%v, %v), want [keep/keep.txt]", subjectPaths(anchorSubs), err)
	}

	// 4. SourceIndex, SourceWorktree (tracked + Untracked), and SourceNoIndex with Selector:
	ws := newMemWorkspace(t, map[string]string{
		"keep/keep.txt":       "hit keep\n",
		"keep/untracked.txt":  "hit untracked\n",
		"skip/untracked2.txt": "hit skip\n",
		"root.txt":            "hit root\n",
	})
	idx := index.New(object.SHA1)
	_ = idx.Set(index.Entry{Path: "keep/keep.txt", Mode: object.ModeRegular, ID: bKeep.ID(), Stage: index.StageMerged})
	_ = idx.Set(index.Entry{Path: "root.txt", Mode: object.ModeRegular, ID: bRoot.ID(), Stage: index.StageMerged})
	idxReader := index.NewReader(idx)

	idxOpts := grep.DefaultSourceOptions()
	idxOpts.Source = grep.Source{Kind: grep.SourceIndex, Index: idxReader, ObjectReader: store}
	idxOpts.Selector = pruningSel
	idxSubs, _, err := grep.EnumerateSubjects(ctx, idxOpts)
	if err != nil || !slices.Equal(subjectPaths(idxSubs), []string{"keep/keep.txt"}) {
		t.Fatalf("SourceIndex Selector = (%v, %v), want [keep/keep.txt]", subjectPaths(idxSubs), err)
	}

	wtOpts := grep.DefaultSourceOptions()
	wtOpts.Source = grep.Source{Kind: grep.SourceWorktree, Workspace: ws, Index: idxReader}
	wtOpts.Untracked = true
	wtOpts.Selector = pruningSel
	wtSubs, _, err := grep.EnumerateSubjects(ctx, wtOpts)
	if err != nil || !slices.Equal(subjectPaths(wtSubs), []string{"keep/keep.txt", "keep/untracked.txt"}) {
		t.Fatalf("SourceWorktree(Untracked) Selector = (%v, %v), want [keep/keep.txt keep/untracked.txt]", subjectPaths(wtSubs), err)
	}

	noIdxOpts := grep.DefaultSourceOptions()
	noIdxOpts.Source = grep.Source{Kind: grep.SourceNoIndex, Workspace: ws}
	noIdxOpts.Selector = pruningSel
	noIdxSubs, _, err := grep.EnumerateSubjects(ctx, noIdxOpts)
	if err != nil || !slices.Equal(subjectPaths(noIdxSubs), []string{"keep/keep.txt", "keep/untracked.txt"}) {
		t.Fatalf("SourceNoIndex Selector = (%v, %v), want [keep/keep.txt keep/untracked.txt]", subjectPaths(noIdxSubs), err)
	}
}
