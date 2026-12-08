package mailmap_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestNilContextPanicsAndAdapterNilGuards(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-inputs",
		"REQ-mailmap-precedence",
	)

	var nilCtx context.Context
	store := newMemObjectStore(object.SHA1)
	blob := mustBlob(t, store, "A <a@x>\n")
	tree := mustBuildTree(t, store)
	ws := mustNewTreeWorkspace(t, object.SHA1)

	assertPanics(t, func() { _, _ = mailmap.Assemble(nilCtx) })
	assertPanics(t, func() { _, _ = mailmap.AssembleCompatibility(nilCtx, mailmap.DefaultCompatibilityOptions()) })
	assertPanics(t, func() {
		_, _ = mailmap.BytesSource([]byte("A <a@x>\n"), mailmap.SourceOrigin{}).Load(nilCtx)
	})
	assertPanics(t, func() { _, _ = mailmap.WorktreeSource(ws, mailmap.SourceOrigin{}).Load(nilCtx) })
	assertPanics(t, func() { _, _ = mailmap.TreeSource(tree, store, mailmap.SourceOrigin{}).Load(nilCtx) })
	assertPanics(t, func() { _, _ = mailmap.ObjectSource(blob, store, mailmap.SourceOrigin{}).Load(nilCtx) })
	assertPanics(t, func() {
		src := mailmap.BlobSpecSource("HEAD:.mailmap", mailmap.BlobResolverFunc(func(context.Context, string) (object.Object, bool, error) {
			return blob, true, nil
		}), store, mailmap.SourceOrigin{})
		_, _ = src.Load(nilCtx)
	})
	assertPanics(t, func() {
		src := mailmap.ExternalFileSource(mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
			return nil, false, nil
		}), mailmap.SourceOrigin{})
		_, _ = src.Load(nilCtx)
	})

	var nilResolver mailmap.BlobResolverFunc
	var nilOpener mailmap.FileOpenerFunc
	assertPanics(t, func() { _, _, _ = nilResolver.ResolveMailmapObject(nilCtx, "HEAD:.mailmap") })
	assertPanics(t, func() { _, _, _ = nilOpener.OpenMailmapFile(nilCtx) })

	ctx := context.Background()
	if obj, found, err := nilResolver.ResolveMailmapObject(ctx, "HEAD:.mailmap"); obj != nil || found || !errors.Is(err, mailmap.ErrInvalidOptions) {
		t.Fatalf("nil BlobResolverFunc = (%v, %v, %v), want ErrInvalidOptions", obj, found, err)
	}
	if rc, found, err := nilOpener.OpenMailmapFile(ctx); rc != nil || found || !errors.Is(err, mailmap.ErrInvalidOptions) {
		t.Fatalf("nil FileOpenerFunc = (%v, %v, %v), want ErrInvalidOptions", rc, found, err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := nilResolver.ResolveMailmapObject(canceledCtx, "HEAD:.mailmap"); !errors.Is(err, mailmap.ErrInvalidOptions) {
		t.Fatalf("nil BlobResolverFunc on canceledCtx = %v, want ErrInvalidOptions ahead of context.Canceled", err)
	}
	if _, _, err := nilOpener.OpenMailmapFile(canceledCtx); !errors.Is(err, mailmap.ErrInvalidOptions) {
		t.Fatalf("nil FileOpenerFunc on canceledCtx = %v, want ErrInvalidOptions ahead of context.Canceled", err)
	}

	nonNilResolver := mailmap.BlobResolverFunc(func(context.Context, string) (object.Object, bool, error) {
		return blob, true, nil
	})
	nonNilOpener := mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
		return nil, false, nil
	})
	if _, _, err := nonNilResolver.ResolveMailmapObject(canceledCtx, "HEAD:.mailmap"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled BlobResolverFunc err = %v, want context.Canceled", err)
	}
	if _, _, err := nonNilOpener.OpenMailmapFile(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled FileOpenerFunc err = %v, want context.Canceled", err)
	}
}

func TestInvalidOptionsRejectedBeforeCancellationAndSourceReads(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-outcomes",
		"REQ-mailmap-precedence",
		"REQ-mailmap-error-data",
	)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	store := newMemObjectStore(object.SHA1)
	tree := mustBuildTree(t, store)
	ws := mustNewTreeWorkspace(t, object.SHA1)

	calledFirst := false
	validFirst := mailmap.ExternalFileSource(mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
		calledFirst = true
		return io.NopCloser(strings.NewReader("Early <e@x>\n")), true, nil
	}), mailmap.SourceOrigin{Kind: mailmap.SourceFile, Name: "early.map"})

	var typedNilResolver mailmap.BlobResolverFunc
	var typedNilOpener mailmap.FileOpenerFunc

	invalidSources := []struct {
		name string
		src  mailmap.Source
	}{
		{"nil workspace", mailmap.WorktreeSource(nil, mailmap.SourceOrigin{})},
		{"nil tree", mailmap.TreeSource(nil, store, mailmap.SourceOrigin{})},
		{"nil object", mailmap.ObjectSource(nil, store, mailmap.SourceOrigin{})},
		{"empty blob spec", mailmap.BlobSpecSource("", mailmap.BlobResolverFunc(func(context.Context, string) (object.Object, bool, error) {
			return nil, false, nil
		}), store, mailmap.SourceOrigin{})},
		{"nil blob resolver", mailmap.BlobSpecSource("HEAD:.mailmap", nil, store, mailmap.SourceOrigin{})},
		{"typed-nil blob resolver", mailmap.BlobSpecSource("HEAD:.mailmap", typedNilResolver, store, mailmap.SourceOrigin{})},
		{"nil file opener", mailmap.ExternalFileSource(nil, mailmap.SourceOrigin{})},
		{"typed-nil file opener", mailmap.ExternalFileSource(typedNilOpener, mailmap.SourceOrigin{})},
		{"unset kind with non-empty name", mailmap.BytesSource([]byte("A <a@x>\n"), mailmap.SourceOrigin{Name: "missing-kind"})},
		{"out-of-range source kind", mailmap.BytesSource([]byte("A <a@x>\n"), mailmap.SourceOrigin{Kind: mailmap.SourceKind(88)})},
	}

	for _, tc := range invalidSources {
		t.Run(tc.name, func(t *testing.T) {
			m, err := mailmap.Assemble(canceledCtx, validFirst, tc.src)
			if m != nil || !errors.Is(err, mailmap.ErrInvalidOptions) {
				t.Fatalf("Assemble(%s) = (%v, %v), want ErrInvalidOptions ahead of context.Canceled", tc.name, m, err)
			}
			if calledFirst {
				t.Fatalf("Assemble(%s) invoked earlier source Load before rejecting invalid source", tc.name)
			}
			if _, lErr := tc.src.Load(canceledCtx); !errors.Is(lErr, mailmap.ErrInvalidOptions) {
				t.Fatalf("Load(%s) = %v, want ErrInvalidOptions ahead of context.Canceled", tc.name, lErr)
			}
		})
	}

	compatInvalid := []struct {
		name string
		opts mailmap.CompatibilityOptions
	}{
		{
			name: "tree and worktree both set",
			opts: mailmap.CompatibilityOptions{
				Tree:     tree,
				Worktree: ws,
			},
		},
		{
			name: "bare with worktree set",
			opts: mailmap.CompatibilityOptions{
				Bare:     true,
				Worktree: ws,
			},
		},
		{
			name: "bare default HEAD:.mailmap without resolver",
			opts: mailmap.CompatibilityOptions{
				Bare: true,
			},
		},
		{
			name: "explicit blob spec without resolver",
			opts: mailmap.CompatibilityOptions{
				BlobSpec: opt.Of("map:custom"),
			},
		},
		{
			name: "explicit blob spec with tree but nil resolver",
			opts: mailmap.CompatibilityOptions{
				Tree:     tree,
				BlobSpec: opt.Of("map:custom"),
			},
		},
		{
			name: "typed-nil file opener in CompatibilityOptions",
			opts: mailmap.CompatibilityOptions{
				File: typedNilOpener,
			},
		},
		{
			name: "invalid origin in CompatibilityOptions",
			opts: mailmap.CompatibilityOptions{
				WorktreeOrigin: mailmap.SourceOrigin{Kind: mailmap.SourceKind(55)},
			},
		},
	}

	for _, tc := range compatInvalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, err := mailmap.AssembleCompatibility(canceledCtx, tc.opts)
			if m != nil || !errors.Is(err, mailmap.ErrInvalidOptions) {
				t.Fatalf("AssembleCompatibility(%s) = (%v, %v), want ErrInvalidOptions ahead of context.Canceled", tc.name, m, err)
			}
		})
	}

	// Valid options with already-canceled context return context.Canceled without reading.
	m, err := mailmap.Assemble(canceledCtx, validFirst)
	if m != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Assemble(valid, canceledCtx) = (%v, %v), want context.Canceled", m, err)
	}
	if calledFirst {
		t.Fatal("valid source Load must not run when ctx is already canceled")
	}
}

func TestCompatibilityOrderBareDefaultExplicitTreeAndImmutability(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-inputs",
		"REQ-mailmap-stable",
		"REQ-mailmap-no-write",
		"REQ-mailmap-order",
		"REQ-mailmap-bare",
		"REQ-mailmap-explicit-tree",
		"REQ-mailmap-absent",
		"REQ-mailmap-live",
		"REQ-mailmap-success",
		"REQ-mailmap-finite",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// BytesSource deep-clones input at construction time.
	mutableBuf := []byte("Immutable <imm@x> <old-imm@x>\n")
	bSrc := mailmap.BytesSource(mutableBuf, mailmap.SourceOrigin{})
	for i := range mutableBuf {
		mutableBuf[i] = '#'
	}
	immMap, err := mailmap.Assemble(ctx, nil, bSrc, nil)
	if err != nil {
		t.Fatalf("Assemble(BytesSource): %v", err)
	}
	if got := immMap.MapIdentity("Orig", "old-imm@x"); got != (mailmap.Identity{Name: "Immutable", Email: "imm@x"}) {
		t.Fatalf("BytesSource mutated after construction: %+v", got)
	}

	// Compatibility order: 1. Worktree .mailmap -> 2. BlobSpec -> 3. File.
	baseWS := mustNewTreeWorkspace(t, object.SHA1)
	mustWriteWSFile(t, baseWS, ".mailmap", strings.Join([]string{
		"WT Only <wt@x> <only-wt@x>",
		"WT Shared <wt-shared@x> <shared@x>",
		"WT Spec <wt-spec@x> SpecPerson <shared@x>",
	}, "\n")+"\n")
	spy := newSpyWorkspace(baseWS)

	blobObj := mustBlob(t, store, strings.Join([]string{
		"Blob Shared <blob-shared@x> <shared@x>",
		"Blob FileMerge <blob-email@x> <merge-file@x>",
	}, "\n"))

	var resolvedSpecs []string
	resolver := mailmap.BlobResolverFunc(func(_ context.Context, spec string) (object.Object, bool, error) {
		resolvedSpecs = append(resolvedSpecs, spec)
		switch spec {
		case "refs/heads/map:both":
			return blobObj, true, nil
		default:
			return nil, false, nil
		}
	})

	fileOpener := mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
		return io.NopCloser(strings.NewReader("FileOnlyName <merge-file@x>\nFile Shared <file-shared@x> <shared@x>\n")), true, nil
	})

	compatMap, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
		Worktree:     spy,
		Objects:      store,
		BlobSpec:     opt.Of("refs/heads/map:both"),
		BlobResolver: resolver,
		File:         fileOpener,
	})
	if err != nil {
		t.Fatalf("AssembleCompatibility: %v", err)
	}
	if spy.writeCount() != 0 {
		t.Fatalf("workspace writeCount = %d, want 0", spy.writeCount())
	}

	// File overrides Blob overrides Worktree for simple email-only entries.
	if got := compatMap.MapIdentity("Anyone", "shared@x"); got != (mailmap.Identity{
		Name:  "File Shared",
		Email: "file-shared@x",
	}) {
		t.Fatalf("simple override across 3 sources = %+v", got)
	}
	// Earlier specific entry in Worktree still beats later simple entries in Blob and File!
	if got := compatMap.MapIdentity("SpecPerson", "shared@x"); got != (mailmap.Identity{
		Name:  "WT Spec",
		Email: "wt-spec@x",
	}) {
		t.Fatalf("specific in worktree vs later generic = %+v", got)
	}
	// Independent field merge from Blob (email) + File (name only).
	if got := compatMap.MapIdentity("Anyone", "merge-file@x"); got != (mailmap.Identity{
		Name:  "FileOnlyName",
		Email: "blob-email@x",
	}) {
		t.Fatalf("cross-source simple merge = %+v", got)
	}

	// Bare default: unset BlobSpec defaults to HEAD:.mailmap, and unresolved
	// HEAD:.mailmap (e.g. unborn HEAD) contributes zero entries.
	var bareLookups []string
	headMailmapBlob := mustBlob(t, store, "BareHEAD <bare@x> <orig@x>")
	bareMap, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
		Bare:    true,
		Objects: store,
		BlobResolver: mailmap.BlobResolverFunc(func(_ context.Context, spec string) (object.Object, bool, error) {
			bareLookups = append(bareLookups, spec)
			if spec == "HEAD:.mailmap" {
				return headMailmapBlob, true, nil
			}
			return nil, false, nil
		}),
	})
	if err != nil {
		t.Fatalf("AssembleCompatibility(bare default): %v", err)
	}
	if !slices.Equal(bareLookups, []string{"HEAD:.mailmap"}) {
		t.Fatalf("bareLookups = %v, want [HEAD:.mailmap]", bareLookups)
	}
	if got := bareMap.MapIdentity("Orig", "orig@x"); got != (mailmap.Identity{Name: "BareHEAD", Email: "bare@x"}) {
		t.Fatalf("bareMap.MapIdentity = %+v", got)
	}

	// Bare with unborn HEAD / missing HEAD:.mailmap succeeds with empty map.
	unbornBareMap, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
		Bare: true,
		BlobResolver: mailmap.BlobResolverFunc(func(context.Context, string) (object.Object, bool, error) {
			return nil, false, nil
		}),
	})
	if err != nil || unbornBareMap.Len() != 0 {
		t.Fatalf("unborn bare map = (%v, %v), want empty map", unbornBareMap, err)
	}

	// Bare with explicit BlobSpec does NOT also read HEAD:.mailmap; explicit
	// empty BlobSpec ("") disables the blob source altogether.
	var customBareLookups []string
	_, err = mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
		Bare:     true,
		BlobSpec: opt.Of("custom:.mailmap"),
		BlobResolver: mailmap.BlobResolverFunc(func(_ context.Context, spec string) (object.Object, bool, error) {
			customBareLookups = append(customBareLookups, spec)
			return nil, false, nil
		}),
	})
	if err != nil || !slices.Equal(customBareLookups, []string{"custom:.mailmap"}) {
		t.Fatalf("bare custom BlobSpec lookups = (%v, %v)", customBareLookups, err)
	}

	disabledBareMap, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
		Bare:     true,
		BlobSpec: opt.Of(""),
	})
	if err != nil || disabledBareMap.Len() != 0 {
		t.Fatalf("bare explicit empty BlobSpec = (%v, %v)", disabledBareMap, err)
	}

	// Explicit Tree selection reads that tree's root .mailmap (including long lines)
	// and ignores worktree / bare HEAD:.mailmap defaults.
	longTreeName := strings.Repeat("T", 1200)
	explicitTree := mustBuildTree(t, store, pathBlobSpec{
		path:    ".mailmap",
		mode:    object.ModeRegular,
		content: longTreeName + " <tree-new@x> <tree-old@x>",
	})
	treeMap, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
		Bare:    true,
		Tree:    explicitTree,
		Objects: store,
	})
	if err != nil {
		t.Fatalf("AssembleCompatibility(explicit Tree): %v", err)
	}
	if got := treeMap.MapIdentity("Old", "tree-old@x"); got != (mailmap.Identity{
		Name:  longTreeName,
		Email: "tree-new@x",
	}) {
		t.Fatalf("explicit Tree lookup = %+v", got)
	}

	// Tree without .mailmap succeeds with zero entries.
	emptyTree := mustBuildTree(t, store, pathBlobSpec{
		path:    "sub/.mailmap",
		mode:    object.ModeRegular,
		content: "IgnoredSubdir <sub@x> <tree-old@x>\n",
	})
	noRootTreeMap, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
		Tree:    emptyTree,
		Objects: store,
	})
	if err != nil || noRootTreeMap.Len() != 0 {
		t.Fatalf("tree with only sub/.mailmap = (Len=%d, err=%v), want 0 entries", noRootTreeMap.Len(), err)
	}
}

func TestWorktreeFinalSymlinkSkippedAndExternalFileUsesSuppliedReader(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-links",
		"REQ-mailmap-absent",
		"REQ-mailmap-no-write",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)

	// 1. Worktree with absent .mailmap contributes zero entries.
	absentWS := newSpyWorkspace(mustNewTreeWorkspace(t, object.SHA1))
	absentMap, err := mailmap.Assemble(ctx, mailmap.WorktreeSource(absentWS, mailmap.SourceOrigin{}))
	if err != nil || absentMap.Len() != 0 {
		t.Fatalf("absent worktree .mailmap = (Len=%d, err=%v)", absentMap.Len(), err)
	}
	if len(absentWS.openedPaths()) != 0 {
		t.Fatalf("openedPaths on absent worktree = %v", absentWS.openedPaths())
	}

	// 2. Worktree where .mailmap is a symbolic link is skipped without calling Open.
	symlinkBase := mustNewTreeWorkspace(t, object.SHA1)
	mustWriteWSFile(t, symlinkBase, "target.map", "SymlinkTarget <sym@x> <orig@x>\n")
	mustSymlinkWS(t, symlinkBase, ".mailmap", "target.map")
	symlinkSpy := newSpyWorkspace(symlinkBase)

	// Combine with an external FileOpener to verify external file still reads
	// its supplied stream while worktree symlink is skipped without opening.
	extOpened := false
	combined, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
		Worktree: symlinkSpy,
		File: mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
			extOpened = true
			return io.NopCloser(strings.NewReader("External <ext@x> <ext-orig@x>\n")), true, nil
		}),
	})
	if err != nil {
		t.Fatalf("AssembleCompatibility(symlink worktree + external file): %v", err)
	}
	if len(symlinkSpy.openedPaths()) != 0 {
		t.Fatalf("worktree symlink .mailmap must NOT be opened, got openedPaths=%v", symlinkSpy.openedPaths())
	}
	if !extOpened {
		t.Fatal("expected external FileOpener to be called")
	}
	if got := combined.MapIdentity("Orig", "orig@x"); got != (mailmap.Identity{Name: "Orig", Email: "orig@x"}) {
		t.Fatalf("symlink worktree .mailmap must contribute zero entries, got %+v", got)
	}
	if got := combined.MapIdentity("Orig", "ext-orig@x"); got != (mailmap.Identity{Name: "External", Email: "ext@x"}) {
		t.Fatalf("external file entry missing: %+v", got)
	}

	// 3. TreeSource with ModeSymlink .mailmap reads its blob bytes directly.
	symlinkModeTree := mustBuildTree(t, store, pathBlobSpec{
		path:    ".mailmap",
		mode:    object.ModeSymlink,
		content: "TreeBlobBytes <tb@x> <orig@x>\n",
	})
	treeSymMap, err := mailmap.Assemble(ctx, mailmap.TreeSource(symlinkModeTree, store, mailmap.SourceOrigin{}))
	if err != nil {
		t.Fatalf("TreeSource(ModeSymlink): %v", err)
	}
	if got := treeSymMap.MapIdentity("Orig", "orig@x"); got != (mailmap.Identity{Name: "TreeBlobBytes", Email: "tb@x"}) {
		t.Fatalf("TreeSource(ModeSymlink) = %+v", got)
	}

	// 4. Worktree TOCTOU race: Lstat sees KindRegular, first Open returns ErrNoEntry,
	//    second Lstat sees ErrNoEntry -> treated as absent without error.
	raceWS := newSpyWorkspace(mustNewTreeWorkspace(t, object.SHA1))
	lstatCalls := 0
	raceWS.lstatHook = func(_ context.Context, path string) (worktree.WorkspaceEntry, bool, error) {
		lstatCalls++
		if lstatCalls == 1 {
			return worktree.WorkspaceEntry{Name: path, Path: path, Kind: worktree.KindRegular}, true, nil
		}
		return worktree.WorkspaceEntry{}, true, &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Op: "lstat", Path: path}
	}
	raceWS.openHook = func(_ context.Context, path string) (io.ReadCloser, bool, error) {
		return nil, true, &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Op: "open", Path: path}
	}
	raceMap, err := mailmap.Assemble(ctx, mailmap.WorktreeSource(raceWS, mailmap.SourceOrigin{}))
	if err != nil || raceMap.Len() != 0 || lstatCalls != 2 {
		t.Fatalf("TOCTOU race = (Len=%d, lstatCalls=%d, err=%v)", raceMap.Len(), lstatCalls, err)
	}
}

func TestSourceFailuresAndNonBlobObjectErrorsRetainOriginAndErrorData(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-source-failure",
		"REQ-mailmap-source-type",
		"REQ-mailmap-outcomes",
		"REQ-mailmap-error-data",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	emptyTree := mustBuildTree(t, store)
	commitObj := mustCommit(t, store, emptyTree)

	// Earlier valid source must NOT be returned as a partial Mailmap when a
	// later source fails!
	earlierValid := mailmap.BytesSource([]byte("Partial <p@x> <orig@x>\n"), mailmap.SourceOrigin{
		Kind: mailmap.SourceBytes,
		Name: "first",
	})

	// 1. BlobSpecSource resolving to a tree ("HEAD:") or commit ("HEAD") fails
	//    with object.ErrUnexpectedObjectType carrying ID and Kind.
	for _, tc := range []struct {
		spec string
		obj  object.Object
		kind object.Kind
	}{
		{"HEAD:", emptyTree, object.KindTree},
		{"HEAD", commitObj, object.KindCommit},
	} {
		origin := mailmap.SourceOrigin{Kind: mailmap.SourceBlob, Name: tc.spec, Detail: "mailmap.blob"}
		src := mailmap.BlobSpecSource(tc.spec, mailmap.BlobResolverFunc(func(context.Context, string) (object.Object, bool, error) {
			return tc.obj, true, nil
		}), store, origin)
		m, err := mailmap.Assemble(ctx, earlierValid, src)
		if m != nil {
			t.Fatalf("Assemble(%s) returned non-nil partial Mailmap on error", tc.spec)
		}
		if !errors.Is(err, object.ErrUnexpectedObjectType) {
			t.Fatalf("Assemble(%s) err = %v, want object.ErrUnexpectedObjectType", tc.spec, err)
		}
		var uErr *object.UnexpectedObjectTypeError
		if !errors.As(err, &uErr) || uErr.ID != tc.obj.ID() || uErr.Expected != object.KindBlob || uErr.Actual != tc.kind {
			t.Fatalf("UnexpectedObjectTypeError(%s) = %+v", tc.spec, uErr)
		}
		var sErr *mailmap.SourceError
		if !errors.As(err, &sErr) || sErr.Origin != origin {
			t.Fatalf("SourceError(%s) = %+v, want origin %+v", tc.spec, sErr, origin)
		}
	}

	// 2. ObjectSource given a non-blob fails identically.
	objSrc := mailmap.ObjectSource(commitObj, store, mailmap.SourceOrigin{})
	if m, err := mailmap.Assemble(ctx, earlierValid, objSrc); m != nil || !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("ObjectSource(commit) = (%v, %v), want ErrUnexpectedObjectType", m, err)
	}

	// 3. TreeSource where root .mailmap is a directory (ModeDir) or gitlink (ModeGitlink).
	dirTree := mustBuildTree(t, store, pathBlobSpec{
		path:    ".mailmap/nested",
		mode:    object.ModeRegular,
		content: "Nested <n@x>\n",
	})
	if m, err := mailmap.Assemble(ctx, earlierValid, mailmap.TreeSource(dirTree, store, mailmap.SourceOrigin{})); m != nil || !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("TreeSource(.mailmap directory) = (%v, %v), want ErrUnexpectedObjectType", m, err)
	} else {
		var uErr *object.UnexpectedObjectTypeError
		if !errors.As(err, &uErr) || uErr.Actual != object.KindTree || uErr.Expected != object.KindBlob {
			t.Fatalf("TreeSource(.mailmap directory) UnexpectedObjectTypeError = %+v", uErr)
		}
	}

	gitlinkEntry, err := object.NewGitlink(object.SHA1, ".mailmap", commitObj.ID())
	if err != nil {
		t.Fatalf("NewGitlink: %v", err)
	}
	gitlinkTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{gitlinkEntry})
	if err != nil {
		t.Fatalf("NewTree(gitlink): %v", err)
	}
	if m, gErr := mailmap.Assemble(ctx, earlierValid, mailmap.TreeSource(gitlinkTree, store, mailmap.SourceOrigin{})); m != nil || !errors.Is(gErr, object.ErrUnexpectedObjectType) {
		t.Fatalf("TreeSource(.mailmap gitlink) = (%v, %v), want ErrUnexpectedObjectType", m, gErr)
	} else {
		var uErr *object.UnexpectedObjectTypeError
		if !errors.As(gErr, &uErr) || uErr.ID != commitObj.ID() || uErr.Actual != object.KindCommit {
			t.Fatalf("TreeSource(.mailmap gitlink) UnexpectedObjectTypeError = %+v", uErr)
		}
	}

	// 4. TreeSource where the tree object itself is missing from object.Reader
	//    must fail with object.ErrNotFound rather than silently succeeding!
	unpersistedBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("X <x@x>\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	unpersistedEntry, err := object.NewEntry("other", object.ModeRegular, unpersistedBlob)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	unpersistedTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{unpersistedEntry})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	lazyMissingTreeObj, err := object.NewLazyObject(unpersistedTree.ID(), object.KindTree, nil, store)
	if err != nil {
		t.Fatalf("NewLazyObject: %v", err)
	}
	if m, mErr := mailmap.Assemble(ctx, earlierValid, mailmap.TreeSource(lazyMissingTreeObj.(object.Tree), store, mailmap.SourceOrigin{})); m != nil || !errors.Is(mErr, object.ErrNotFound) {
		t.Fatalf("TreeSource(missing tree object) = (%v, %v), want object.ErrNotFound", m, mErr)
	}

	// 5. WorktreeSource where .mailmap is a directory, KindOther, or fails Read/Close.
	dirWS := mustNewTreeWorkspace(t, object.SHA1)
	mustMkdirWS(t, dirWS, ".mailmap")
	wtOrigin := mailmap.SourceOrigin{Kind: mailmap.SourceWorktree, Name: ".mailmap"}
	if m, dErr := mailmap.Assemble(ctx, earlierValid, mailmap.WorktreeSource(dirWS, wtOrigin)); m != nil || !errors.Is(dErr, worktree.ErrStorageFailure) {
		t.Fatalf("WorktreeSource(directory) = (%v, %v), want worktree.ErrStorageFailure", m, dErr)
	}

	otherWS := newSpyWorkspace(mustNewTreeWorkspace(t, object.SHA1))
	otherWS.lstatHook = func(_ context.Context, path string) (worktree.WorkspaceEntry, bool, error) {
		return worktree.WorkspaceEntry{Name: path, Path: path, Kind: worktree.KindOther}, true, nil
	}
	if m, oErr := mailmap.Assemble(ctx, earlierValid, mailmap.WorktreeSource(otherWS, wtOrigin)); m != nil || !errors.Is(oErr, worktree.ErrStorageFailure) {
		t.Fatalf("WorktreeSource(KindOther) = (%v, %v), want worktree.ErrStorageFailure", m, oErr)
	}

	readBoom := errors.New("disk read boom")
	closeBoom := errors.New("close boom")
	readFailWS := newSpyWorkspace(mustNewTreeWorkspace(t, object.SHA1))
	mustWriteWSFile(t, readFailWS.base, ".mailmap", "A <a@x>\n")
	frc := &failingReadCloser{readErr: readBoom}
	readFailWS.openHook = func(context.Context, string) (io.ReadCloser, bool, error) {
		return frc, true, nil
	}
	if m, rErr := mailmap.Assemble(ctx, earlierValid, mailmap.WorktreeSource(readFailWS, wtOrigin)); m != nil || !errors.Is(rErr, readBoom) || !frc.closed {
		t.Fatalf("WorktreeSource(readErr) = (%v, %v, closed=%v)", m, rErr, frc.closed)
	}

	closeFailRC := &failingReadCloser{r: strings.NewReader("A <a@x>\n"), closeErr: closeBoom}
	readFailWS.openHook = func(context.Context, string) (io.ReadCloser, bool, error) {
		return closeFailRC, true, nil
	}
	if m, cErr := mailmap.Assemble(ctx, earlierValid, mailmap.WorktreeSource(readFailWS, wtOrigin)); m != nil || !errors.Is(cErr, closeBoom) {
		t.Fatalf("WorktreeSource(closeErr) = (%v, %v)", m, cErr)
	}

	// 6. ExternalFileSource: opener error, read error, close error, and found=false closing non-nil rc.
	openerBoom := errors.New("permission denied")
	fileOrigin := mailmap.SourceOrigin{Kind: mailmap.SourceFile, Name: "/restricted/mailmap"}
	if m, fErr := mailmap.Assemble(ctx, earlierValid, mailmap.ExternalFileSource(mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
		return nil, false, openerBoom
	}), fileOrigin)); m != nil || !errors.Is(fErr, openerBoom) {
		t.Fatalf("ExternalFileSource(openerBoom) = (%v, %v)", m, fErr)
	} else {
		var sErr *mailmap.SourceError
		if !errors.As(fErr, &sErr) || sErr.Origin != fileOrigin {
			t.Fatalf("ExternalFileSource SourceError = %+v", sErr)
		}
	}

	extReadFail := &failingReadCloser{readErr: readBoom}
	if m, fErr := mailmap.Assemble(ctx, earlierValid, mailmap.ExternalFileSource(mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
		return extReadFail, true, nil
	}), fileOrigin)); m != nil || !errors.Is(fErr, readBoom) || !extReadFail.closed {
		t.Fatalf("ExternalFileSource(readBoom) = (%v, %v, closed=%v)", m, fErr, extReadFail.closed)
	}

	extCloseFail := &failingReadCloser{r: strings.NewReader("A <a@x>\n"), closeErr: closeBoom}
	if m, fErr := mailmap.Assemble(ctx, earlierValid, mailmap.ExternalFileSource(mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
		return extCloseFail, true, nil
	}), fileOrigin)); m != nil || !errors.Is(fErr, closeBoom) {
		t.Fatalf("ExternalFileSource(closeBoom) = (%v, %v)", m, fErr)
	}

	notFoundRC := &failingReadCloser{}
	if m, fErr := mailmap.Assemble(ctx, mailmap.ExternalFileSource(mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
		return notFoundRC, false, nil
	}), fileOrigin)); fErr != nil || m.Len() != 0 || !notFoundRC.closed {
		t.Fatalf("ExternalFileSource(found=false, non-nil rc) = (Len=%d, closed=%v, err=%v)", m.Len(), notFoundRC.closed, fErr)
	}

	// 7. BlobSpecSource resolver error propagates inside SourceError.
	revBoom := errors.New("corrupt ref store")
	if m, bErr := mailmap.Assemble(ctx, earlierValid, mailmap.BlobSpecSource("HEAD:.mailmap", mailmap.BlobResolverFunc(func(context.Context, string) (object.Object, bool, error) {
		return nil, false, revBoom
	}), store, mailmap.SourceOrigin{})); m != nil || !errors.Is(bErr, revBoom) {
		t.Fatalf("BlobSpecSource(revBoom) = (%v, %v)", m, bErr)
	}
}

func TestAssembleMultiSourceRapidEquivalence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-inputs",
		"REQ-mailmap-order",
		"REQ-mailmap-live",
		"REQ-mailmap-finite",
	)

	linesPool := []string{
		"Alpha <alpha@x> <u1@x>",
		"Beta <u1@x>",
		"<beta2@x> <u1@x>",
		"SpecAlpha <sa@x> UserOne <u1@x>",
		"<spec-only@x> UserOne <u1@x>",
		"Gamma <gamma@x> <u2@x>",
		"# comment <u1@x>",
	}

	rapid.Check(t, func(t *rapid.T) {
		ctx := context.Background()
		nSources := rapid.IntRange(0, 5).Draw(t, "nSources")
		var sources []mailmap.Source
		var combinedEntries []mailmap.Entry

		for i := range nSources {
			if rapid.Bool().Draw(t, "absentSource") {
				sources = append(sources, mailmap.ExternalFileSource(mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
					return nil, false, nil
				}), mailmap.SourceOrigin{Kind: mailmap.SourceFile, Name: "absent"}))
				continue
			}
			nLines := rapid.IntRange(0, 4).Draw(t, "nLines")
			var selected []string
			for range nLines {
				selected = append(selected, rapid.SampledFrom(linesPool).Draw(t, "line"))
			}
			payload := []byte(strings.Join(selected, "\n"))
			orig := mailmap.SourceOrigin{
				Kind: mailmap.SourceBytes,
				Name: string(rune('a' + i)),
			}
			sources = append(sources, mailmap.BytesSource(payload, orig))
			parsed := mailmap.ParseBytes(payload, orig)
			combinedEntries = append(combinedEntries, parsed...)
		}

		assembled, err := mailmap.Assemble(ctx, sources...)
		if err != nil {
			t.Fatalf("Assemble: %v", err)
		}
		direct := mailmap.NewFromEntries(combinedEntries)

		if !slices.Equal(assembled.Entries(), direct.Entries()) {
			t.Fatalf("Entries mismatch:\nassembled: %+v\ndirect:    %+v", assembled.Entries(), direct.Entries())
		}
		for _, qName := range []string{"", "UserOne", "USERONE", "Other"} {
			for _, qEmail := range []string{"u1@x", "U1@X", "u2@x", "unmapped@x"} {
				if got, want := assembled.MapIdentity(qName, qEmail), direct.MapIdentity(qName, qEmail); got != want {
					t.Fatalf("MapIdentity(%q, %q) = %+v, want %+v", qName, qEmail, got, want)
				}
			}
		}
	})
}
