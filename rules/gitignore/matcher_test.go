package gitignore_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestMatcherAssemblyAndPrecedenceErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-assembly-success",
		"REQ-worktree-rules-assembly-outcomes",
		"REQ-worktree-rules-assembly-cancel",
		"REQ-worktree-rules-live-assembly",
		"REQ-worktree-rules-query-precedence",
		"REQ-worktree-rules-ignore-outcomes",
		"REQ-worktree-rules-ignore-size-result",
		"REQ-worktree-rules-ignore-read-failure",
		"REQ-worktree-rules-optional",
	)

	defOpts := gitignore.DefaultOptions()
	if defOpts.Tree != nil || len(defOpts.InlineSources) != 0 || len(defOpts.ExternalSources) != 0 || defOpts.CaseFold || defOpts.CacheSources {
		t.Fatalf("DefaultOptions() = %+v, want zero Options", defOpts)
	}

	assertPanics(t, func() {
		_, _ = gitignore.NewMatcher(nil, gitignore.DefaultOptions())
	})

	ctx := context.Background()
	m, err := gitignore.NewMatcher(ctx, gitignore.DefaultOptions())
	if err != nil {
		t.Fatalf("NewMatcher(default): %v", err)
	}
	assertPanics(t, func() {
		_, _ = m.Check(nil, "a.txt", false)
	})
	assertPanics(t, func() {
		_, _ = m.IsIgnored(nil, "a.txt", false)
	})

	// REQ-worktree-rules-assembly-cancel: already-cancelled context fails before reading sources.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	extTouched := false
	_, err = gitignore.NewMatcher(cancelledCtx, gitignore.Options{
		ExternalSources: []gitignore.Source{
			gitignore.NewSource(gitignore.SourceExternal, "ext", func(_ context.Context) (gitignore.SourceData, error) {
				extTouched = true
				return gitignore.SourceData{}, nil
			}),
		},
	})
	if !errors.Is(err, context.Canceled) || extTouched {
		t.Fatalf("cancelled NewMatcher = %v (extTouched=%v), want context.Canceled with zero source reads", err, extTouched)
	}

	// Oversized local, user, and explicit external sources fail at assembly with *LimitExceededError.
	for _, tc := range []struct {
		kind gitignore.SourceKind
		name string
	}{
		{gitignore.SourceLocal, "info/exclude"},
		{gitignore.SourceUser, "xdg/git/ignore"},
		{gitignore.SourceExternal, "custom.ignore"},
	} {
		oversized := gitignore.NewSource(tc.kind, tc.name, func(_ context.Context) (gitignore.SourceData, error) {
			return gitignore.SourceData{
				Present:    true,
				Data:       []byte("*.log\n"),
				ActualSize: gitignore.MaxIgnoreSourceSize + 1,
			}, nil
		})
		_, aErr := gitignore.NewMatcher(ctx, gitignore.Options{
			ExternalSources: []gitignore.Source{oversized},
		})
		var limErr *gitignore.LimitExceededError
		if !errors.Is(aErr, gitignore.ErrLimitExceeded) || !errors.As(aErr, &limErr) {
			t.Fatalf("oversized %s error = %v, want *LimitExceededError", tc.name, aErr)
		}
		if limErr.Source != tc.name || limErr.Size != gitignore.MaxIgnoreSourceSize+1 || limErr.Limit != gitignore.MaxIgnoreSourceSize {
			t.Fatalf("LimitExceededError = %+v", limErr)
		}
	}

	// Absent optional external source succeeds with empty rules; unreadable external source fails assembly.
	absentExt := gitignore.NewSource(gitignore.SourceUser, "missing-user-ignore", func(_ context.Context) (gitignore.SourceData, error) {
		return gitignore.SourceData{Present: false}, nil
	})
	mOpt, err := gitignore.NewMatcher(ctx, gitignore.Options{
		ExternalSources: []gitignore.Source{nil, absentExt},
	})
	if err != nil {
		t.Fatalf("absent optional external failed: %v", err)
	}
	if ig, err := mOpt.IsIgnored(ctx, "a.txt", false); err != nil || ig {
		t.Fatalf("IsIgnored with absent optional external = (%v, %v)", ig, err)
	}

	extBoom := errors.New("permission denied")
	unreadableExt := gitignore.NewSource(gitignore.SourceLocal, "info/exclude", func(_ context.Context) (gitignore.SourceData, error) {
		return gitignore.SourceData{}, extBoom
	})
	if _, err := gitignore.NewMatcher(ctx, gitignore.Options{ExternalSources: []gitignore.Source{unreadableExt}}); !errors.Is(err, extBoom) {
		t.Fatalf("unreadable external = %v, want %v", err, extBoom)
	}

	// Invalid SourceKind and truncated non-oversized payloads are rejected.
	if _, err := gitignore.NewMatcher(ctx, gitignore.Options{
		ExternalSources: []gitignore.Source{gitignore.NewBytesSource(0, "bad-kind", []byte("*.x\n"))},
	}); err == nil {
		t.Fatal("expected error for invalid SourceKind(0)")
	}
	truncatedExt := gitignore.NewSource(gitignore.SourceExternal, "trunc.ignore", func(_ context.Context) (gitignore.SourceData, error) {
		return gitignore.SourceData{
			Present:    true,
			Data:       []byte("*.log\n"),
			ActualSize: 100,
		}, nil
	})
	if _, err := gitignore.NewMatcher(ctx, gitignore.Options{ExternalSources: []gitignore.Source{truncatedExt}}); err == nil {
		t.Fatal("expected error for truncated non-oversized external SourceData")
	}
	mTruncTree, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: gitignore.TreeSourceFunc(func(_ context.Context, _ string) (gitignore.TreeResult, error) {
			return gitignore.TreeResult{
				Available:  true,
				Data:       []byte("*.log\n"),
				ActualSize: 100,
			}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mTruncTree.Check(ctx, "a.log", false); err == nil {
		t.Fatal("expected error for truncated non-oversized TreeResult")
	}

	// REQ-worktree-rules-query-precedence: invalid path fails with ErrOutsideRoot BEFORE cancelled context and BEFORE source access.
	treeReads := 0
	dynReads := 0
	mPrec, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: gitignore.TreeSourceFunc(func(_ context.Context, _ string) (gitignore.TreeResult, error) {
			treeReads++
			return gitignore.TreeResult{}, nil
		}),
		ExternalSources: []gitignore.Source{
			gitignore.NewSource(gitignore.SourceExternal, "dyn", func(_ context.Context) (gitignore.SourceData, error) {
				dynReads++
				return gitignore.SourceData{Present: true, Data: []byte("*.x\n")}, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("NewMatcher(mPrec): %v", err)
	}
	dynReads = 0 // reset post-assembly count

	invalidPaths := []string{"", "/abs", "trail/", "a//b", ".", "./a", "a/.", "..", "../a", "a/../b", "a\x00b"}
	for _, bad := range invalidPaths {
		if _, err := mPrec.Check(cancelledCtx, bad, false); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("Check(%q) with cancelled ctx = %v, want ErrOutsideRoot", bad, err)
		}
		if _, err := mPrec.IsIgnored(cancelledCtx, bad, true); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("IsIgnored(%q) with cancelled ctx = %v, want ErrOutsideRoot", bad, err)
		}
	}
	if _, err := mPrec.Check(cancelledCtx, "valid/file.txt", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("Check(valid) with cancelled ctx = %v, want context.Canceled", err)
	}
	if treeReads != 0 || dynReads != 0 {
		t.Fatalf("sources accessed despite precedence rejection: treeReads=%d dynReads=%d", treeReads, dynReads)
	}

	var nilMatcher *gitignore.Matcher
	if _, err := nilMatcher.Check(cancelledCtx, "../bad", false); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("nilMatcher.Check(../bad) = %v, want ErrOutsideRoot", err)
	}
	if _, err := nilMatcher.Check(cancelledCtx, "ok.txt", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("nilMatcher.Check(cancelled) = %v, want context.Canceled", err)
	}
	if res, err := nilMatcher.Check(ctx, "ok.txt", false); err != nil || res.Ignored || res.HasOrigin {
		t.Fatalf("nilMatcher.Check(ok) = (%+v, %v)", res, err)
	}
}

func TestMatcherSyntaxEscapesSpacesBOMZeroAndPrefixRules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-ignore-lines",
		"REQ-worktree-rules-ignore-comments",
		"REQ-worktree-rules-ignore-spaces",
		"REQ-worktree-rules-negation",
		"REQ-worktree-rules-escapes",
		"REQ-worktree-rules-directory-pattern",
		"REQ-worktree-rules-basename",
		"REQ-worktree-rules-anchored",
		"REQ-worktree-rules-prefix-match",
		"REQ-worktree-rules-case",
		"REQ-worktree-rules-malformed-glob",
		"REQ-worktree-rules-ignore-zero",
	)

	ctx := context.Background()
	rootRules := "\xef\xbb\xbf" + // UTF-8 BOM discarded on line 1
		"# comment line 1\r\n" + // line 1
		"\n" + // line 2 empty
		"  leading-space.txt   \r\n" + // line 3: leading spaces kept, trailing unescaped spaces trimmed
		"escaped-space\\   \n" + // line 4: '\ ' kept, subsequent unescaped spaces trimmed
		"tab-end\t\n" + // line 5: trailing tab retained
		"dangling-slash   \\\n" + // line 6: spaces retained when ending in unmatched backslash
		"\\#hash.txt\n" + // line 7: literal leading '#'
		"\\!bang.txt\n" + // line 8: literal leading '!'
		"onlydir/\n" + // line 9: directory-only basename rule
		"/root-only.txt\n" + // line 10: anchored to base root
		"sub/anchored.txt\n" + // line 11: interior slash anchors to base
		"di**/b\n" + // line 12: retained prefix byte means '**' is NOT at component boundary
		"dir/**/c\n" + // line 13: component-boundary '**' matches 0 or more dirs
		"[unclosed\n" + // line 14: malformed bracket glob fails to match without failing parse
		"nul-trunc.txt\x00ignored-tail\n" + // line 15: truncated at NUL byte
		"*.log\n" + // line 16: suffix basename fast-path
		"!keep.log" // line 17: final line without LF + negation

	tree := gitignore.BytesTreeSource(map[string]gitignore.ByteTreeEntry{
		".gitignore": {Data: []byte(rootRules)},
	})
	m, err := gitignore.NewMatcher(ctx, gitignore.Options{Tree: tree})
	if err != nil {
		t.Fatalf("NewMatcher: %v", err)
	}

	cases := []struct {
		path    string
		isDir   bool
		ignored bool
		hasOrig bool
		line    int
		pattern string
		neg     bool
	}{
		{"  leading-space.txt", false, true, true, 3, "  leading-space.txt", false},
		{"leading-space.txt", false, false, false, 0, "", false},
		{"escaped-space ", false, true, true, 4, "escaped-space\\ ", false},
		{"tab-end\t", false, true, true, 5, "tab-end\t", false},
		{"#hash.txt", false, true, true, 7, "\\#hash.txt", false},
		{"!bang.txt", false, true, true, 8, "\\!bang.txt", false},
		{"onlydir", false, false, false, 0, "", false},
		{"nested/onlydir", true, true, true, 9, "onlydir/", false},
		{"root-only.txt", false, true, true, 10, "/root-only.txt", false},
		{"nested/root-only.txt", false, false, false, 0, "", false},
		{"sub/anchored.txt", false, true, true, 11, "sub/anchored.txt", false},
		{"x/sub/anchored.txt", false, false, false, 0, "", false},
		{"di/b", false, true, true, 12, "di**/b", false},
		{"dir/b", false, true, true, 12, "di**/b", false},
		{"di/x/b", false, false, false, 0, "", false},
		{"dib", false, false, false, 0, "", false},
		{"dir/c", false, true, true, 13, "dir/**/c", false},
		{"dir/x/y/c", false, true, true, 13, "dir/**/c", false},
		{"[unclosed", false, false, false, 0, "", false},
		{"nul-trunc.txt", false, true, true, 15, "nul-trunc.txt", false},
		{"deep/app.log", false, true, true, 16, "*.log", false},
		{"deep/keep.log", false, false, true, 17, "!keep.log", true},
	}

	for _, tc := range cases {
		res, err := m.Check(ctx, tc.path, tc.isDir)
		if err != nil {
			t.Fatalf("Check(%q, isDir=%v) error: %v", tc.path, tc.isDir, err)
		}
		if res.Ignored != tc.ignored || res.HasOrigin != tc.hasOrig {
			t.Fatalf("Check(%q, isDir=%v) = (ignored=%v, hasOrigin=%v, orig=%+v), want (ignored=%v, hasOrigin=%v)",
				tc.path, tc.isDir, res.Ignored, res.HasOrigin, res.Origin, tc.ignored, tc.hasOrig)
		}
		if tc.hasOrig {
			wantOrig := gitignore.Origin{
				Kind:     gitignore.SourceTree,
				Source:   ".gitignore",
				Line:     tc.line,
				Pattern:  tc.pattern,
				Negative: tc.neg,
			}
			if res.Origin != wantOrig {
				t.Fatalf("Check(%q, isDir=%v) Origin = %+v, want %+v", tc.path, tc.isDir, res.Origin, wantOrig)
			}
		} else if !res.Origin.IsZero() {
			t.Fatalf("Check(%q) expected zero Origin, got %+v", tc.path, res.Origin)
		}
	}

	// CaseFold: false vs true across base prefixes, basenames, suffixes, and anchored paths.
	cfTree := gitignore.BytesTreeSource(map[string]gitignore.ByteTreeEntry{
		".gitignore":     {Data: []byte("Src/Top/*.Md\n")},
		"src/.gitignore": {Data: []byte("*.Obj\n/Build/Out.bin\n")},
	})
	mSens, err := gitignore.NewMatcher(ctx, gitignore.Options{Tree: cfTree, CaseFold: false})
	if err != nil {
		t.Fatal(err)
	}
	mFold, err := gitignore.NewMatcher(ctx, gitignore.Options{Tree: cfTree, CaseFold: true})
	if err != nil {
		t.Fatal(err)
	}
	if ig, err := mSens.IsIgnored(ctx, "src/main.obj", false); err != nil || ig {
		t.Fatalf("case-sensitive src/main.obj = (%v, %v), want false", ig, err)
	}
	if ig, err := mFold.IsIgnored(ctx, "src/main.obj", false); err != nil || !ig {
		t.Fatalf("case-folded src/main.obj = (%v, %v), want true", ig, err)
	}
	if ig, err := mFold.IsIgnored(ctx, "src/build/out.bin", false); err != nil || !ig {
		t.Fatalf("case-folded src/build/out.bin = (%v, %v), want true", ig, err)
	}
	if ig, err := mFold.IsIgnored(ctx, "src/top/readme.md", false); err != nil || !ig {
		t.Fatalf("case-folded src/top/readme.md = (%v, %v), want true", ig, err)
	}
}

func TestMatcherSourceOrderOriginStandardExcludesAndTrackedIndependence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-explicit",
		"REQ-worktree-rules-local-files",
		"REQ-worktree-rules-external-base",
		"REQ-worktree-rules-ignore-order",
		"REQ-worktree-rules-ignore-file-order",
		"REQ-worktree-rules-ignore-answer",
		"REQ-worktree-rules-ignore-origin",
		"REQ-worktree-rules-subject-kind",
		"REQ-worktree-rules-tracked",
		"REQ-worktree-rules-live-query",
		"REQ-worktree-rules-finite",
	)

	ctx := context.Background()

	beforeExt := gitignore.NewBytesSource(gitignore.SourceExternal, "before.ignore", []byte("rank*\n*.before\n"))
	userExt := gitignore.NewBytesSource(gitignore.SourceUser, "xdg/git/ignore", []byte("!rank-user\nrank-local\n"))
	localExt := gitignore.NewBytesSource(gitignore.SourceLocal, "info/exclude", []byte("!rank-local\nrank-after\n"))
	afterExt := gitignore.NewBytesSource(gitignore.SourceExternal, "after.ignore", []byte("!rank-after\nrank-root\n"))

	externals := gitignore.ExpandExternalEntries([]gitignore.ExternalEntry{
		gitignore.ExplicitExternal(beforeExt),
		gitignore.StandardExcludes(),
		gitignore.ExplicitExternal(afterExt),
	}, userExt, localExt)

	tree := gitignore.BytesTreeSource(map[string]gitignore.ByteTreeEntry{
		".gitignore":     {Data: []byte("!rank-root\nrank-sub\n")},
		"a/.gitignore":   {Data: []byte("!rank-sub\nrank-deep\n")},
		"a/b/.gitignore": {Data: []byte("!rank-deep\nrank-inl1\n")},
	})

	m, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: tree,
		InlineSources: []gitignore.InlineSource{
			{Name: "inline-1", Patterns: []string{"!a/b/rank-inl1", "a/b/rank-inl2"}},
			{Name: "inline-2", Patterns: []string{"first-pat", "!a/b/rank-inl2"}},
		},
		ExternalSources: externals,
	})
	if err != nil {
		t.Fatalf("NewMatcher: %v", err)
	}

	checks := []struct {
		path    string
		ignored bool
		origin  gitignore.Origin
	}{
		{
			path:    "a/b/rank-inl2",
			ignored: false,
			origin:  gitignore.Origin{Kind: gitignore.SourceInline, Source: "inline-2", Line: 2, Pattern: "!a/b/rank-inl2", Negative: true},
		},
		{
			path:    "a/b/rank-inl1",
			ignored: false,
			origin:  gitignore.Origin{Kind: gitignore.SourceInline, Source: "inline-1", Line: 1, Pattern: "!a/b/rank-inl1", Negative: true},
		},
		{
			path:    "a/b/rank-deep",
			ignored: false,
			origin:  gitignore.Origin{Kind: gitignore.SourceTree, Source: "a/b/.gitignore", Line: 1, Pattern: "!rank-deep", Negative: true},
		},
		{
			path:    "a/b/rank-sub",
			ignored: false,
			origin:  gitignore.Origin{Kind: gitignore.SourceTree, Source: "a/.gitignore", Line: 1, Pattern: "!rank-sub", Negative: true},
		},
		{
			path:    "a/b/rank-root",
			ignored: false,
			origin:  gitignore.Origin{Kind: gitignore.SourceTree, Source: ".gitignore", Line: 1, Pattern: "!rank-root", Negative: true},
		},
		{
			path:    "a/b/rank-after",
			ignored: false,
			origin:  gitignore.Origin{Kind: gitignore.SourceExternal, Source: "after.ignore", Line: 1, Pattern: "!rank-after", Negative: true},
		},
		{
			path:    "a/b/rank-local",
			ignored: false,
			origin:  gitignore.Origin{Kind: gitignore.SourceLocal, Source: "info/exclude", Line: 1, Pattern: "!rank-local", Negative: true},
		},
		{
			path:    "a/b/rank-user",
			ignored: false,
			origin:  gitignore.Origin{Kind: gitignore.SourceUser, Source: "xdg/git/ignore", Line: 1, Pattern: "!rank-user", Negative: true},
		},
		{
			path:    "a/b/rank-before-only",
			ignored: true,
			origin:  gitignore.Origin{Kind: gitignore.SourceExternal, Source: "before.ignore", Line: 1, Pattern: "rank*", Negative: false},
		},
	}

	for _, tc := range checks {
		res, err := m.Check(ctx, tc.path, false)
		if err != nil {
			t.Fatalf("Check(%q): %v", tc.path, err)
		}
		if res.Ignored != tc.ignored || !res.HasOrigin || res.Origin != tc.origin {
			t.Fatalf("Check(%q) = %+v, want ignored=%v origin=%+v", tc.path, res, tc.ignored, tc.origin)
		}
	}

	// REQ-worktree-rules-tracked: direct ignore evaluation classifies tracked paths by rules independently of tracking.
	objs := newMemObjectStore(object.SHA1)
	trackedBlob := mustBlob(t, objs, "tracked content\n")
	skipIgnoreBlob := mustBlob(t, objs, "*.tracked-log\n")
	idx, err := index.NewFromOrderedEntries(object.SHA1, 3, []index.Entry{
		{Path: ".gitignore", Mode: object.ModeRegular, ID: skipIgnoreBlob.ID(), Stage: index.StageMerged, Flags: index.Flags{SkipWorktree: true}},
		{Path: "app.tracked-log", Mode: object.ModeRegular, ID: trackedBlob.ID(), Stage: index.StageMerged},
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws := mustNewTreeWorkspace(t, object.SHA1)
	mustWriteWSFile(t, ws, "app.tracked-log", "tracked content\n")

	mFallback, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: gitignore.FallbackTreeSource(
			gitignore.WorkspaceTreeSource(ws),
			gitignore.IndexSkipWorktreeSource(index.NewReader(idx), objs),
		),
	})
	if err != nil {
		t.Fatal(err)
	}
	tRes, err := mFallback.Check(ctx, "app.tracked-log", false)
	if err != nil || !tRes.Ignored || tRes.Origin.Pattern != "*.tracked-log" {
		t.Fatalf("tracked path ignore evaluation = (%+v, %v), want ignored via skip-worktree .gitignore", tRes, err)
	}
}

func TestMatcherParentExclusionRootDownwardWalkAndLeadingSymlinks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-tree-files",
		"REQ-worktree-rules-parent-exclusion",
		"REQ-worktree-rules-parent-walk",
		"REQ-worktree-rules-ignore-leading-link",
		"REQ-worktree-rules-directory-pattern",
	)

	ctx := context.Background()

	// 1. Excluded ancestor stops root-downward walk BEFORE reading child .gitignore (even if child .gitignore would error or negate!).
	var accessed []string
	tree := gitignore.TreeSourceFunc(func(_ context.Context, rel string) (gitignore.TreeResult, error) {
		accessed = append(accessed, rel)
		switch rel {
		case ".gitignore":
			return gitignore.TreeResult{Available: true, Data: []byte("vendor/\n"), ActualSize: 8}, nil
		case "vendor/.gitignore", "vendor/pkg/.gitignore":
			return gitignore.TreeResult{}, errors.New("must never read rule files inside excluded ancestor")
		case "open/.gitignore":
			return gitignore.TreeResult{Available: true, Data: []byte("!keep.txt\n*.txt\n"), ActualSize: 16}, nil
		case "dirsubject/.gitignore":
			return gitignore.TreeResult{}, errors.New("must never read subject/.gitignore when evaluating subject itself")
		default:
			return gitignore.TreeResult{Available: false}, nil
		}
	})
	m, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: tree,
		InlineSources: []gitignore.InlineSource{
			{Name: "cli", Patterns: []string{"!vendor/pkg/keep.go"}}, // descendant inclusion cannot override excluded parent!
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := m.Check(ctx, "vendor/pkg/keep.go", false)
	if err != nil {
		t.Fatalf("Check(vendor/pkg/keep.go) unexpectedly read child .gitignore: %v", err)
	}
	wantVendorOrig := gitignore.Origin{
		Kind:    gitignore.SourceTree,
		Source:  ".gitignore",
		Line:    1,
		Pattern: "vendor/",
	}
	if !res.Ignored || !res.HasOrigin || res.Origin != wantVendorOrig {
		t.Fatalf("Check(vendor/pkg/keep.go) = %+v, want ignored with %+v", res, wantVendorOrig)
	}
	if !slices.Equal(accessed, []string{".gitignore"}) {
		t.Fatalf("accessed = %v, want only [\".gitignore\"]", accessed)
	}

	// Querying a directory subject ("dirsubject", isDir=true) must NOT read "dirsubject/.gitignore"!
	accessed = nil
	dirSubjRes, err := m.Check(ctx, "dirsubject", true)
	if err != nil || dirSubjRes.Ignored {
		t.Fatalf("Check(dirsubject, isDir=true) = (%+v, %v)", dirSubjRes, err)
	}
	if !slices.Equal(accessed, []string{".gitignore"}) {
		t.Fatalf("accessed for dirsubject = %v, want only [\".gitignore\"]", accessed)
	}

	// Re-including an ancestor directory with '!vendor/' allows descent into vendor/.gitignore.
	mReincludeParent, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: gitignore.BytesTreeSource(map[string]gitignore.ByteTreeEntry{
			".gitignore":        {Data: []byte("vendor/\n")},
			"vendor/.gitignore": {Data: []byte("*.o\n!keep.o\n")},
		}),
		InlineSources: []gitignore.InlineSource{
			{Name: "cli", Patterns: []string{"!vendor/"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reRes, err := mReincludeParent.Check(ctx, "vendor/keep.o", false)
	if err != nil || reRes.Ignored || !reRes.HasOrigin || reRes.Origin.Source != "vendor/.gitignore" || !reRes.Origin.Negative {
		t.Fatalf("Check(vendor/keep.o) with !vendor/ = (%+v, %v)", reRes, err)
	}

	// 2. Leading symbolic link in workspace refuses query with ErrNoEntry (inside root) or ErrOutsideRoot (escaping root).
	ws := mustNewTreeWorkspace(t, object.SHA1)
	mustWriteWSFile(t, ws, ".gitignore", "*.ignored\nlinkdir/\n")
	mustMkdirWS(t, ws, "real")
	mustWriteWSFile(t, ws, "real/.gitignore", "*.secret\n")
	mustSymlinkWS(t, ws, "linkdir", "real")
	mustSymlinkWS(t, ws, "esclink", "../outside")

	spy := newSpyWorkspace(ws)
	mWS, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: gitignore.WorkspaceTreeSource(spy),
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = mWS.Check(ctx, "linkdir/file.secret", false)
	var wsErr *worktree.WorkspaceError
	if !errors.Is(err, worktree.ErrNoEntry) || !errors.As(err, &wsErr) || wsErr.Path != "linkdir" {
		t.Fatalf("Check(linkdir/file.secret) = %v (%+v), want ErrNoEntry with Path=linkdir", err, wsErr)
	}
	if slices.Contains(spy.openedPaths(), "linkdir/.gitignore") || slices.Contains(spy.openedPaths(), "real/.gitignore") {
		t.Fatalf("must not open rules through leading symlink: opened=%v", spy.openedPaths())
	}

	// Even when an outer ancestor directory ("excldir/") is excluded in .gitignore, a leading symlink
	// beneath it ("excldir/innerlink/secret.txt" or "excldir/esc/secret.txt") MUST still be refused!
	mustWriteWSFile(t, ws, ".gitignore", "*.ignored\nlinkdir/\nexcldir/\n")
	mustMkdirWS(t, ws, "excldir")
	mustSymlinkWS(t, ws, "excldir/innerlink", "../real")
	mustSymlinkWS(t, ws, "excldir/esc", "../../outside")
	if _, err := mWS.Check(ctx, "excldir/innerlink/secret.txt", false); !errors.Is(err, worktree.ErrNoEntry) || !errors.As(err, &wsErr) || wsErr.Path != "excldir/innerlink" {
		t.Fatalf("Check(excldir/innerlink/secret.txt) = %v (%+v), want ErrNoEntry with Path=excldir/innerlink", err, wsErr)
	}
	if _, err := mWS.Check(ctx, "excldir/esc/secret.txt", false); !errors.Is(err, worktree.ErrOutsideRoot) || !errors.As(err, &wsErr) || wsErr.Path != "excldir/esc/secret.txt" {
		t.Fatalf("Check(excldir/esc/secret.txt) = %v (%+v), want ErrOutsideRoot with Path=excldir/esc/secret.txt", err, wsErr)
	}

	// Multi-hop symlink chain where hop1 resolves inside root ("real") and hop2 inside "real" escapes root.
	mustSymlinkWS(t, ws, "real/hop2", "../../outside")
	mustSymlinkWS(t, ws, "excldir/hop1", "../real")
	if _, err := mWS.Check(ctx, "excldir/hop1/hop2/secret.txt", false); !errors.Is(err, worktree.ErrOutsideRoot) || !errors.As(err, &wsErr) || wsErr.Path != "excldir/hop1/hop2/secret.txt" {
		t.Fatalf("Check(excldir/hop1/hop2/secret.txt) = %v (%+v), want ErrOutsideRoot with Path=excldir/hop1/hop2/secret.txt", err, wsErr)
	}

	_, err = mWS.Check(ctx, "esclink/file.txt", false)
	if !errors.Is(err, worktree.ErrOutsideRoot) || !errors.As(err, &wsErr) || wsErr.Path != "esclink/file.txt" {
		t.Fatalf("Check(esclink/file.txt) = %v (%+v), want ErrOutsideRoot with Path=esclink/file.txt", err, wsErr)
	}

	// Subject itself is a symlink (isDir=false): NOT a leading symlink, and does NOT match 'linkdir/' directory-only rule!
	symSubjRes, err := mWS.Check(ctx, "linkdir", false)
	if err != nil || symSubjRes.Ignored {
		t.Fatalf("Check(linkdir, isDir=false) = (%+v, %v), want not ignored", symSubjRes, err)
	}
}

func TestMatcherOversizedDiagnosticsCachingLiveUpdatesAndMutationSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-ignore-size",
		"REQ-worktree-rules-ignore-size-result",
		"REQ-worktree-rules-diagnostics",
		"REQ-worktree-rules-lazy",
		"REQ-worktree-rules-fresh-files",
		"REQ-worktree-rules-value-stable",
	)

	ctx := context.Background()

	// 1. Standalone oversized in-tree .gitignore emits DiagOversizedSource without failing Check.
	var treeLoads atomic.Int32
	standaloneTree := gitignore.TreeSourceFunc(func(_ context.Context, rel string) (gitignore.TreeResult, error) {
		treeLoads.Add(1)
		if rel == ".gitignore" {
			return gitignore.TreeResult{
				Available:  true,
				Data:       []byte("*.oversized\n"),
				ActualSize: gitignore.MaxIgnoreSourceSize + 1,
			}, nil
		}
		return gitignore.TreeResult{
			Available:  true,
			Data:       []byte("*.sub\n"),
			ActualSize: 6,
		}, nil
	})

	mCached, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree:         standaloneTree,
		CacheSources: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if treeLoads.Load() != 0 {
		t.Fatalf("NewMatcher eagerly read TreeSource before first Check: loads=%d", treeLoads.Load())
	}

	// Concurrent queries on CacheSources: true must be race-free and return identical diagnostics every time.
	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, cErr := mCached.Check(ctx, "a/test.sub", false)
			if cErr != nil {
				errs <- cErr
				return
			}
			if !r.Ignored || len(r.Diagnostics) != 1 || r.Diagnostics[0].Source != ".gitignore" {
				errs <- errors.New("unexpected cached result or diagnostics")
				return
			}
			// Mutate caller's returned Diagnostics slice to verify cache isolation.
			r.Diagnostics[0].Source = "mutated-by-caller"
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for gErr := range errs {
		t.Fatalf("concurrent cached Check error: %v", gErr)
	}

	coldLoads := treeLoads.Load()
	if coldLoads < 2 || coldLoads > 2*workers {
		t.Fatalf("cold cached TreeSource load count = %d, want in [2, %d]", coldLoads, 2*workers)
	}

	verifyRes, err := mCached.Check(ctx, "a/test.oversized", false)
	if err != nil || verifyRes.Ignored || len(verifyRes.Diagnostics) != 1 || verifyRes.Diagnostics[0].Source != ".gitignore" {
		t.Fatalf("post-concurrency Check = (%+v, %v)", verifyRes, err)
	}
	if treeLoads.Load() != coldLoads {
		t.Fatalf("warm cached TreeSource load count = %d, want unchanged %d", treeLoads.Load(), coldLoads)
	}

	// 2. Live mode (CacheSources: false) observes fresh workspace .gitignore replacements and dynamic external updates.
	ws := mustNewTreeWorkspace(t, object.SHA1)
	mustWriteWSFile(t, ws, ".gitignore", "*.v1\n")

	var dynContent atomic.Value
	dynContent.Store(gitignore.SourceData{
		Present: true,
		Data:    []byte("*.ext1\n"),
	})
	dynExt := gitignore.NewSource(gitignore.SourceLocal, "info/exclude", func(_ context.Context) (gitignore.SourceData, error) {
		return dynContent.Load().(gitignore.SourceData), nil
	})

	inlSlice := []gitignore.InlineSource{{Name: "inl", Patterns: []string{"*.inl"}}}
	extSlice := []gitignore.Source{dynExt}

	mLive, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree:            gitignore.WorkspaceTreeSource(ws),
		InlineSources:   inlSlice,
		ExternalSources: extSlice,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Mutating caller's input slices after NewMatcher must have zero effect (REQ-worktree-rules-value-stable).
	inlSlice[0].Patterns[0] = "*.mutated"
	inlSlice[0].Name = "mutated"
	extSlice[0] = nil

	if res, err := mLive.Check(ctx, "f.inl", false); err != nil || !res.Ignored || res.Origin.Source != "inl" {
		t.Fatalf("after caller slice mutation: (%+v, %v)", res, err)
	}
	if ig, err := mLive.IsIgnored(ctx, "f.v1", false); err != nil || !ig {
		t.Fatalf("initial v1 = (%v, %v), want true", ig, err)
	}
	if ig, err := mLive.IsIgnored(ctx, "f.ext1", false); err != nil || !ig {
		t.Fatalf("initial ext1 = (%v, %v), want true", ig, err)
	}

	// Replace .gitignore and dynamic external source; next Check must observe both replacements!
	mustWriteWSFile(t, ws, ".gitignore", "*.v2\n")
	dynContent.Store(gitignore.SourceData{
		Present: true,
		Data:    []byte("*.ext2\n"),
	})
	if ig, err := mLive.IsIgnored(ctx, "f.v1", false); err != nil || ig {
		t.Fatalf("after replacement v1 = (%v, %v), want false", ig, err)
	}
	if ig, err := mLive.IsIgnored(ctx, "f.v2", false); err != nil || !ig {
		t.Fatalf("after replacement v2 = (%v, %v), want true", ig, err)
	}
	if ig, err := mLive.IsIgnored(ctx, "f.ext2", false); err != nil || !ig {
		t.Fatalf("after replacement ext2 = (%v, %v), want true", ig, err)
	}

	// Dynamic external growing past MaxIgnoreSourceSize fails subsequent live Check with ErrLimitExceeded.
	dynContent.Store(gitignore.SourceData{
		Present:    true,
		Data:       []byte("*.huge\n"),
		ActualSize: gitignore.MaxIgnoreSourceSize + 1,
	})
	if _, err := mLive.Check(ctx, "f.v2", false); !errors.Is(err, gitignore.ErrLimitExceeded) {
		t.Fatalf("oversized live external on Check = %v, want ErrLimitExceeded", err)
	}
}

func TestRapidMatcherDifferentialAndCachingEquivalence(t *testing.T) {
	t.Parallel()

	atomGen := rapid.SampledFrom([]string{"a", "A", "b", "sub", "Sub", "foo.txt", "FOO.TXT", "bar.log", "build"})
	patGen := rapid.SampledFrom([]string{
		"*.txt",
		"!*.txt",
		"*.LOG",
		"!foo.txt",
		"build/",
		"!build/",
		"/a",
		"!/a",
		"a/b",
		"**/bar.log",
		"!**/bar.log",
		"# comment",
		"",
	})

	rapid.Check(t, func(t *rapid.T) {
		ctx := context.Background()
		caseFold := rapid.Bool().Draw(t, "caseFold")

		makeFile := func(label string) ([]byte, bool) {
			if !rapid.Bool().Draw(t, "present_"+label) {
				return nil, false
			}
			lines := rapid.SliceOfN(patGen, 0, 5).Draw(t, "lines_"+label)
			var raw []byte
			for _, l := range lines {
				raw = append(raw, l...)
				raw = append(raw, '\n')
			}
			return raw, true
		}

		entries := make(map[string]gitignore.ByteTreeEntry)
		for _, ruleRel := range []string{".gitignore", "a/.gitignore", "a/b/.gitignore", "build/.gitignore"} {
			if raw, ok := makeFile(ruleRel); ok {
				entries[ruleRel] = gitignore.ByteTreeEntry{Data: raw}
			}
		}
		if rapid.IntRange(0, 5).Draw(t, "oversizedTree") == 0 {
			entries["sub/.gitignore"] = gitignore.ByteTreeEntry{Data: []byte("*.txt\n")}
		}

		inlPatterns := rapid.SliceOfN(patGen, 0, 4).Draw(t, "inline")
		extLines := rapid.SliceOfN(patGen, 0, 4).Draw(t, "external")
		var extRaw []byte
		for _, l := range extLines {
			extRaw = append(extRaw, l...)
			extRaw = append(extRaw, '\n')
		}

		baseTree := gitignore.BytesTreeSource(entries)
		wrappedTree := gitignore.TreeSourceFunc(func(ctx context.Context, rel string) (gitignore.TreeResult, error) {
			if rel == "sub/.gitignore" {
				if _, has := entries["sub/.gitignore"]; has {
					return gitignore.TreeResult{
						Available:  true,
						Data:       []byte("*.txt\n"),
						ActualSize: gitignore.MaxIgnoreSourceSize + 1,
					}, nil
				}
			}
			return baseTree.ReadIgnoreFile(ctx, rel)
		})

		baseOpts := gitignore.Options{
			Tree: wrappedTree,
			InlineSources: []gitignore.InlineSource{
				{Name: "cli", Patterns: inlPatterns},
			},
			ExternalSources: []gitignore.Source{
				gitignore.NewBytesSource(gitignore.SourceLocal, "info/exclude", extRaw),
			},
			CaseFold:     caseFold,
			CacheSources: false,
		}
		cachedOpts := baseOpts
		cachedOpts.CacheSources = true

		mUncached, err := gitignore.NewMatcher(ctx, baseOpts)
		if err != nil {
			t.Fatalf("NewMatcher(uncached): %v", err)
		}
		mCached, err := gitignore.NewMatcher(ctx, cachedOpts)
		if err != nil {
			t.Fatalf("NewMatcher(cached): %v", err)
		}

		for q := range 8 {
			segs := rapid.SliceOfN(atomGen, 1, 4).Draw(t, "segs")
			subj := segs[0]
			for _, s := range segs[1:] {
				subj += "/" + s
			}
			isDir := rapid.Bool().Draw(t, "isDir")

			r1, err1 := mUncached.Check(ctx, subj, isDir)
			r2, err2 := mCached.Check(ctx, subj, isDir)
			if (err1 != nil) != (err2 != nil) {
				t.Fatalf("query %d (%q) error mismatch: %v vs %v", q, subj, err1, err2)
			}
			if err1 != nil {
				continue
			}
			if r1.Ignored != r2.Ignored || r1.HasOrigin != r2.HasOrigin || r1.Origin != r2.Origin || !slices.Equal(r1.Diagnostics, r2.Diagnostics) {
				t.Fatalf("query %d (%q, isDir=%v) cached mismatch:\nuncached=%+v\ncached  =%+v", q, subj, isDir, r1, r2)
			}
			ig, igErr := mCached.IsIgnored(ctx, subj, isDir)
			if igErr != nil || ig != r2.Ignored {
				t.Fatalf("IsIgnored(%q) = (%v, %v), want (%v, nil)", subj, ig, igErr, r2.Ignored)
			}
			if r1.HasOrigin == r1.Origin.IsZero() {
				t.Fatalf("HasOrigin=%v disagrees with Origin.IsZero()=%v: %+v", r1.HasOrigin, r1.Origin.IsZero(), r1.Origin)
			}
			if r1.Ignored && (!r1.HasOrigin || r1.Origin.Negative) {
				t.Fatalf("Ignored=true requires positive Origin, got %+v", r1)
			}
			if !r1.Ignored && r1.HasOrigin && !r1.Origin.Negative {
				t.Fatalf("Ignored=false with HasOrigin=true requires Negative=true, got %+v", r1)
			}
		}
	})
}

func TestMatcherUncachedLiveMemoTransitionsAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var extMu sync.RWMutex
	extBuf := []byte("*.ext\n")
	extData := gitignore.SourceData{
		Present:    true,
		Data:       extBuf,
		ActualSize: int64(len(extBuf)),
	}
	var extReads atomic.Int64

	extSrc := gitignore.NewSource(gitignore.SourceExternal, "live-ext", func(_ context.Context) (gitignore.SourceData, error) {
		extReads.Add(1)
		extMu.RLock()
		defer extMu.RUnlock()
		return extData, nil
	})

	var treeMu sync.RWMutex
	rootBuf := []byte("*.log\n")
	treeFiles := map[string]gitignore.TreeResult{
		".gitignore": {
			Available:  true,
			Data:       rootBuf,
			ActualSize: int64(len(rootBuf)),
		},
	}
	var treeReads atomic.Int64

	treeSrc := gitignore.TreeSourceFunc(func(_ context.Context, rel string) (gitignore.TreeResult, error) {
		treeReads.Add(1)
		treeMu.RLock()
		defer treeMu.RUnlock()
		return treeFiles[rel], nil
	})

	m, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree:            treeSrc,
		ExternalSources: []gitignore.Source{extSrc},
		CacheSources:    false,
	})
	if err != nil {
		t.Fatalf("NewMatcher: %v", err)
	}

	// 1. Repeated queries hit live memo while still reading fresh sources every time.
	extBefore := extReads.Load()
	treeBefore := treeReads.Load()
	for i := range 3 {
		rLog, err := m.Check(ctx, "app.log", false)
		if err != nil || !rLog.Ignored || rLog.Origin.Source != ".gitignore" {
			t.Fatalf("iter %d app.log = (%+v, %v)", i, rLog, err)
		}
		rExt, err := m.Check(ctx, "tmp.ext", false)
		if err != nil || !rExt.Ignored || rExt.Origin.Source != "live-ext" {
			t.Fatalf("iter %d tmp.ext = (%+v, %v)", i, rExt, err)
		}
	}
	if extReads.Load()-extBefore != 6 || treeReads.Load()-treeBefore != 6 {
		t.Fatalf("expected 6 fresh reads each across 6 Check calls, got ext=%d tree=%d", extReads.Load()-extBefore, treeReads.Load()-treeBefore)
	}

	// 2. Mutating caller-owned backing buffers in place forces live re-parse on next read.
	treeMu.Lock()
	copy(rootBuf, "*.bak\n")
	treeMu.Unlock()
	extMu.Lock()
	copy(extBuf, "*.old\n")
	extMu.Unlock()

	if ig, err := m.IsIgnored(ctx, "app.log", false); err != nil || ig {
		t.Fatalf("stale memo hit for app.log after in-place edit: (%v, %v)", ig, err)
	}
	if ig, err := m.IsIgnored(ctx, "app.bak", false); err != nil || !ig {
		t.Fatalf("missed updated rule app.bak: (%v, %v)", ig, err)
	}
	if ig, err := m.IsIgnored(ctx, "tmp.ext", false); err != nil || ig {
		t.Fatalf("stale memo hit for tmp.ext after in-place edit: (%v, %v)", ig, err)
	}
	if ig, err := m.IsIgnored(ctx, "tmp.old", false); err != nil || !ig {
		t.Fatalf("missed updated rule tmp.old: (%v, %v)", ig, err)
	}

	// 3. Size boundary transitions at MaxIgnoreSourceSize (accepted) vs MaxIgnoreSourceSize+1 (rejected).
	boundaryData := make([]byte, gitignore.MaxIgnoreSourceSize)
	for i := range boundaryData {
		boundaryData[i] = 'a'
	}
	boundaryData[0] = '#'
	copy(boundaryData[len(boundaryData)-len("\n*.lim\n"):], "\n*.lim\n")
	treeMu.Lock()
	treeFiles[".gitignore"] = gitignore.TreeResult{
		Available:  true,
		Data:       boundaryData,
		ActualSize: gitignore.MaxIgnoreSourceSize,
	}
	treeMu.Unlock()
	extMu.Lock()
	extData = gitignore.SourceData{
		Present:    true,
		Data:       boundaryData,
		ActualSize: gitignore.MaxIgnoreSourceSize,
	}
	extMu.Unlock()

	if ig, err := m.IsIgnored(ctx, "x.lim", false); err != nil || !ig {
		t.Fatalf("exact MaxIgnoreSourceSize at boundary: (%v, %v), want (true, nil)", ig, err)
	}

	// Exceeding MaxIgnoreSourceSize on ExternalSource -> LimitExceededError & evicts memo.
	extMu.Lock()
	extData.ActualSize = gitignore.MaxIgnoreSourceSize + 1
	extMu.Unlock()
	var limErr *gitignore.LimitExceededError
	if _, err := m.Check(ctx, "x.lim", false); !errors.As(err, &limErr) {
		t.Fatalf("MaxIgnoreSourceSize+1 on external source: got %v, want LimitExceededError", err)
	}

	// Absent ExternalSource + oversized TreeSource -> DiagOversizedSource.
	extMu.Lock()
	extData = gitignore.SourceData{Present: false}
	extMu.Unlock()
	treeMu.Lock()
	tr := treeFiles[".gitignore"]
	tr.ActualSize = gitignore.MaxIgnoreSourceSize + 1
	treeFiles[".gitignore"] = tr
	treeMu.Unlock()

	rOver, err := m.Check(ctx, "x.lim", false)
	if err != nil || rOver.Ignored || len(rOver.Diagnostics) != 1 || rOver.Diagnostics[0].Kind != gitignore.DiagOversizedSource {
		t.Fatalf("MaxIgnoreSourceSize+1 on tree source = (%+v, %v), want DiagOversizedSource", rOver, err)
	}

	treeMu.Lock()
	delete(treeFiles, ".gitignore")
	treeMu.Unlock()
	if ig, err := m.IsIgnored(ctx, "x.lim", false); err != nil || ig {
		t.Fatalf("after deleting .gitignore: (%v, %v), want (false, nil)", ig, err)
	}

	// 4. Concurrent Check/IsIgnored calls racing with live rule flips.
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := range 40 {
				if id == 0 {
					treeMu.Lock()
					if step%3 == 0 {
						delete(treeFiles, ".gitignore")
					} else {
						raw := []byte("*.gen\n!keep.gen\n")
						treeFiles[".gitignore"] = gitignore.TreeResult{
							Available:  true,
							Data:       raw,
							ActualSize: int64(len(raw)),
						}
					}
					treeMu.Unlock()

					extMu.Lock()
					if step%4 == 0 {
						extData = gitignore.SourceData{Present: false}
					} else {
						raw := []byte("sub/*.tmp\n")
						extData = gitignore.SourceData{
							Present:    true,
							Data:       raw,
							ActualSize: int64(len(raw)),
						}
					}
					extMu.Unlock()
					continue
				}
				if _, err := m.Check(ctx, "a.gen", false); err != nil {
					t.Errorf("concurrent Check(a.gen): %v", err)
					return
				}
				if _, err := m.IsIgnored(ctx, "sub/x.tmp", false); err != nil {
					t.Errorf("concurrent IsIgnored(sub/x.tmp): %v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

type countingIgnoreIndexReader struct {
	mu    sync.RWMutex
	idx   *index.Index
	reads atomic.Int64
}

func (r *countingIgnoreIndexReader) Format() object.Format {
	return object.SHA1
}

func (r *countingIgnoreIndexReader) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	r.reads.Add(1)
	r.mu.RLock()
	idx := r.idx
	r.mu.RUnlock()
	return index.NewReader(idx).ReadIndex(ctx)
}

func TestMatcherIndexSnapshotPerQueryCacheAndAncestorPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	objs := newMemObjectStore(object.SHA1)
	rootIgnore := mustBlob(t, objs, "*.root\n")
	deepIgnore := mustBlob(t, objs, "*.deep\n!keep.deep\n")

	idx1, err := index.NewFromOrderedEntries(object.SHA1, 2, []index.Entry{
		{Path: ".gitignore", Mode: object.ModeRegular, ID: rootIgnore.ID(), Stage: index.StageMerged},
		{Path: "a/b/c/.gitignore", Mode: object.ModeRegular, ID: deepIgnore.ID(), Stage: index.StageMerged},
	}, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	ws := mustNewTreeWorkspace(t, object.SHA1)
	mustSymlinkWS(t, ws, "esc", "../outside")
	mustMkdirWS(t, ws, "realdir")
	mustSymlinkWS(t, ws, "inlink", "realdir")

	// 1. CacheSources: true snapshots IndexTreeSource once at NewMatcher (including inside FallbackTreeSource),
	//    caches per-directory rule frames across concurrent queries, and preserves AncestorChecker symlink-escape
	//    error precedence identically to CacheSources: false.
	cntCached := &countingIgnoreIndexReader{idx: idx1}
	fbCached := gitignore.FallbackTreeSource(
		gitignore.WorkspaceTreeSource(ws),
		gitignore.IndexTreeSource(cntCached, objs),
	)
	mCached, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree:            fbCached,
		ExternalSources: []gitignore.Source{gitignore.NewBytesSource(gitignore.SourceLocal, "info/exclude", []byte("*.local\n"))},
		CacheSources:    true,
	})
	if err != nil {
		t.Fatalf("NewMatcher(cached): %v", err)
	}
	if got := cntCached.reads.Load(); got != 0 {
		t.Fatalf("CacheSources=true ReadIndex count before first query = %d, want 0 (lazy snapshot)", got)
	}
	warmRes, err := mCached.Check(ctx, "a/b/c/d/x.deep", false)
	if err != nil || !warmRes.Ignored {
		t.Fatalf("warm cached Check = (%+v, %v), want Ignored=true", warmRes, err)
	}
	if got := cntCached.reads.Load(); got != 1 {
		t.Fatalf("CacheSources=true ReadIndex count after warm query = %d, want 1", got)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			paths := []struct {
				p    string
				want bool
			}{
				{"a/b/c/d/x.deep", true},
				{"a/b/c/d/keep.deep", false},
				{"a/b/y.root", true},
				{"z/w.local", true},
			}
			for step := range 20 {
				tc := paths[(id+step)%len(paths)]
				res, cErr := mCached.Check(ctx, tc.p, false)
				if cErr != nil || res.Ignored != tc.want {
					t.Errorf("concurrent cached Check(%q) = (%+v, %v), want Ignored=%v", tc.p, res, cErr, tc.want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if got := cntCached.reads.Load(); got != 1 {
		t.Fatalf("CacheSources=true ReadIndex count after concurrent queries = %d, want 1", got)
	}

	mUncachedSym, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree:         fbCached,
		CacheSources: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, symSubj := range []struct {
		path    string
		wantErr error
	}{
		{"esc/a/b/file.txt", worktree.ErrOutsideRoot},
		{"inlink/a/b/file.txt", worktree.ErrNoEntry},
	} {
		_, errCached := mCached.Check(ctx, symSubj.path, false)
		_, errUncached := mUncachedSym.Check(ctx, symSubj.path, false)
		if !errors.Is(errCached, symSubj.wantErr) || !errors.Is(errUncached, symSubj.wantErr) {
			t.Fatalf("symlink ancestor %q: cached=%v uncached=%v, want %v", symSubj.path, errCached, errUncached, symSubj.wantErr)
		}
	}

	// 2. CacheSources: false memoizes ReadIndex within a single multi-level Check call (1 ReadIndex across 5
	//    ancestor probes), then re-reads fresh on the next Check call!
	cntLive := &countingIgnoreIndexReader{idx: idx1}
	mLive, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree:         gitignore.IndexTreeSource(cntLive, objs),
		CacheSources: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := mLive.Check(ctx, "a/b/c/d/x.deep", false)
	if err != nil || !res1.Ignored {
		t.Fatalf("live Check 1 = (%+v, %v), want Ignored=true", res1, err)
	}
	if got := cntLive.reads.Load(); got != 1 {
		t.Fatalf("CacheSources=false ReadIndex count for 5-level query = %d, want 1", got)
	}

	// Update live index to drop a/b/c/.gitignore; next Check must re-read once and see updated index!
	idx2, err := index.NewFromOrderedEntries(object.SHA1, 2, []index.Entry{
		{Path: ".gitignore", Mode: object.ModeRegular, ID: rootIgnore.ID(), Stage: index.StageMerged},
	}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	cntLive.mu.Lock()
	cntLive.idx = idx2
	cntLive.mu.Unlock()

	res2, err := mLive.Check(ctx, "a/b/c/d/x.deep", false)
	if err != nil || res2.Ignored {
		t.Fatalf("live Check 2 after index update = (%+v, %v), want Ignored=false", res2, err)
	}
	if got := cntLive.reads.Load(); got != 2 {
		t.Fatalf("CacheSources=false ReadIndex count across 2 queries = %d, want 2", got)
	}

	// 3. Re-entrant ReadIndex callback safety under CacheSources: true (no lock held across IndexTreeSource I/O).
	var mReentrant *gitignore.Matcher
	reentrantIdx := &reentrantIgnoreIndexReader{
		idx: idx1,
		onRead: func(rCtx context.Context) error {
			_, nErr := mReentrant.Check(rCtx, "nested.root", false)
			return nErr
		},
	}
	mReentrant, err = gitignore.NewMatcher(ctx, gitignore.Options{
		Tree:         gitignore.IndexTreeSource(reentrantIdx, objs),
		CacheSources: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reRes, err := mReentrant.Check(ctx, "a/b/c/d/x.deep", false)
	if err != nil || !reRes.Ignored {
		t.Fatalf("reentrant Check = (%+v, %v), want Ignored=true", reRes, err)
	}
}

type reentrantIgnoreIndexReader struct {
	entered atomic.Bool
	idx     *index.Index
	onRead  func(context.Context) error
}

func (r *reentrantIgnoreIndexReader) Format() object.Format { return object.SHA1 }

func (r *reentrantIgnoreIndexReader) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	if r.entered.CompareAndSwap(false, true) && r.onRead != nil {
		if err := r.onRead(ctx); err != nil {
			return index.Snapshot{}, err
		}
	}
	return index.NewReader(r.idx).ReadIndex(ctx)
}
