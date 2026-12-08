package submodule_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestEnumsAndSettingParsers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-declarations",
	)

	if submodule.UpdateKind(0).Valid() || submodule.UpdateKind(0).String() != "unset" {
		t.Fatal("zero UpdateKind must be unset")
	}
	if submodule.UpdateKind(99).Valid() || !strings.HasPrefix(submodule.UpdateKind(99).String(), "update-kind(") {
		t.Fatal("out-of-range UpdateKind must be invalid")
	}
	if (submodule.UpdateStrategy{Kind: submodule.UpdateCheckout, Command: "bad"}).Valid() {
		t.Fatal("non-command UpdateStrategy with Command must be invalid")
	}
	if (submodule.UpdateStrategy{}).Valid() || (submodule.UpdateStrategy{}).String() != "unset" {
		t.Fatal("zero UpdateStrategy must be unset")
	}

	for _, tc := range []struct {
		raw  string
		kind submodule.UpdateKind
		cmd  string
		ok   bool
	}{
		{"checkout", submodule.UpdateCheckout, "", true},
		{"rebase", submodule.UpdateRebase, "", true},
		{"merge", submodule.UpdateMerge, "", true},
		{"none", submodule.UpdateNone, "", true},
		{"!custom --flag", submodule.UpdateCommand, "custom --flag", true},
		{"!", submodule.UpdateCommand, "", true},
		{"", 0, "", false},
		{"unknown", 0, "", false},
	} {
		got, ok := submodule.ParseUpdateStrategy(tc.raw)
		if ok != tc.ok || got.Kind != tc.kind || got.Command != tc.cmd {
			t.Fatalf("ParseUpdateStrategy(%q) = (%+v, %v)", tc.raw, got, ok)
		}
		if ok && (!got.Valid() || got.String() != tc.raw) {
			t.Fatalf("UpdateStrategy round-trip(%q) = (%v, %q)", tc.raw, got.Valid(), got.String())
		}
	}

	if submodule.IgnoreMode(0).Valid() || submodule.IgnoreMode(0).String() != "unset" || submodule.IgnoreMode(99).Valid() {
		t.Fatal("IgnoreMode zero/out-of-range check failed")
	}
	for _, raw := range []string{"none", "untracked", "dirty", "all"} {
		m, ok := submodule.ParseIgnoreMode(raw)
		if !ok || !m.Valid() || m.String() != raw {
			t.Fatalf("ParseIgnoreMode(%q) = (%v, %v)", raw, m, ok)
		}
	}
	if _, ok := submodule.ParseIgnoreMode("bogus"); ok {
		t.Fatal("ParseIgnoreMode(bogus) unexpectedly succeeded")
	}

	if submodule.FetchRecurseMode(0).Valid() || submodule.FetchRecurseMode(0).String() != "unset" || submodule.FetchRecurseMode(99).Valid() {
		t.Fatal("FetchRecurseMode zero/out-of-range check failed")
	}
	for _, tc := range []struct {
		raw       string
		valueless bool
		want      submodule.FetchRecurseMode
		ok        bool
	}{
		{"", true, submodule.FetchRecurseOn, true},
		{"true", false, submodule.FetchRecurseOn, true},
		{"yes", false, submodule.FetchRecurseOn, true},
		{"1", false, submodule.FetchRecurseOn, true},
		{"false", false, submodule.FetchRecurseOff, true},
		{"no", false, submodule.FetchRecurseOff, true},
		{"0", false, submodule.FetchRecurseOff, true},
		{"on-demand", false, submodule.FetchRecurseOnDemand, true},
		{"maybe", false, 0, false},
	} {
		got, ok := submodule.ParseFetchRecurseMode(tc.raw, tc.valueless)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("ParseFetchRecurseMode(%q, %v) = (%v, %v), want (%v, %v)",
				tc.raw, tc.valueless, got, ok, tc.want, tc.ok)
		}
	}

	if submodule.WarningKind(0).Valid() || submodule.WarningKind(0).String() != "unset" || submodule.WarningKind(99).Valid() {
		t.Fatal("WarningKind zero/out-of-range check failed")
	}
	if submodule.WarnDuplicateSetting.String() != "duplicate-setting" ||
		submodule.WarnInvalidIgnore.String() != "invalid-ignore" ||
		submodule.WarnInvalidFetchRecurse.String() != "invalid-fetch-recurse" {
		t.Fatal("unexpected WarningKind string labels")
	}
}

func TestParseDeclarationsFirstWinsWarningsAndUnsafeClassification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-declarations",
	)

	// Nil receiver safety on DeclarationSet.
	var nilSet *submodule.DeclarationSet
	if nilSet.Len() != 0 || nilSet.Declarations() != nil || nilSet.Warnings() != nil {
		t.Fatal("nil DeclarationSet must behave as empty")
	}
	if _, ok := nilSet.ByName("x"); ok {
		t.Fatal("nil ByName must return false")
	}
	if _, ok := nilSet.ByPath("x"); ok {
		t.Fatal("nil ByPath must return false")
	}

	raw := []byte(`
[core]
	bare = false
[submodule]
	active = .
[submodule ""]
[submodule "alpha"]
	path = shared/path
	path = alpha/second
	url = https://example.com/alpha.git
	url = https://example.com/alpha-two.git
	update = rebase
	branch = main
	ignore = bogus-ignore
	fetchRecurseSubmodules = on-demand
	shallow = true
[submodule "beta"]
	path = shared/path
	url = ./rel/beta.git
	update = !echo forbidden
	fetchRecurseSubmodules
[submodule "../traversal"]
	path = clean/path
	url = https://example.com/t.git
`)

	// DefaultParseOptions: FirstWins == false (INI last-wins), later path assignment wins ByPath.
	lastWins, err := submodule.ParseDeclarations(raw, submodule.DefaultParseOptions())
	if err != nil {
		t.Fatalf("ParseDeclarations(last-wins): %v", err)
	}
	if lastWins.Len() != 4 {
		t.Fatalf("Len() = %d, want 4", lastWins.Len())
	}

	emptyDecl, ok := lastWins.ByName("")
	if !ok || emptyDecl.Safe() || emptyDecl.Unsafe.Cause != submodule.UnsafeEmptyName {
		t.Fatalf("empty section = (%+v, %v), want UnsafeEmptyName", emptyDecl, ok)
	}

	alpha, ok := lastWins.ByName("alpha")
	if !ok || !alpha.Safe() || alpha.Path != "alpha/second" || alpha.URL != "https://example.com/alpha-two.git" ||
		alpha.Update.Kind != submodule.UpdateRebase || alpha.Branch != "main" ||
		alpha.HasIgnore || alpha.FetchRecurse != submodule.FetchRecurseOnDemand || !alpha.Shallow {
		t.Fatalf("alpha(last-wins) = %+v", alpha)
	}

	beta, ok := lastWins.ByName("beta")
	if !ok || beta.Safe() || beta.Unsafe.Cause != submodule.UnsafeCommandUpdate ||
		beta.Update.Kind != submodule.UpdateCommand || beta.Update.Command != "echo forbidden" ||
		beta.FetchRecurse != submodule.FetchRecurseOn {
		t.Fatalf("beta = %+v", beta)
	}

	trav, ok := lastWins.ByName("../traversal")
	if !ok || trav.Safe() || trav.Unsafe.Cause != submodule.UnsafeDotDotName {
		t.Fatalf("traversal = %+v", trav)
	}

	byShared, ok := lastWins.ByPath("shared/path")
	if !ok || byShared.Name != "beta" {
		t.Fatalf("ByPath(shared/path) under last-wins = (%+v, %v), want beta", byShared, ok)
	}
	if len(lastWins.Warnings()) != 1 || lastWins.Warnings()[0].Kind != submodule.WarnInvalidIgnore {
		t.Fatalf("warnings(last-wins) = %+v, want 1 WarnInvalidIgnore", lastWins.Warnings())
	}

	// FirstWins: true (blob semantics) keeps first path/url and emits WarnDuplicateSetting.
	firstWins, err := submodule.ParseDeclarations(raw, submodule.ParseOptions{
		Origin:    config.Origin{Kind: config.OriginKindBlob, Name: ".gitmodules"},
		FirstWins: true,
	})
	if err != nil {
		t.Fatalf("ParseDeclarations(first-wins): %v", err)
	}
	alphaFW, _ := firstWins.ByName("alpha")
	if alphaFW.Path != "shared/path" || alphaFW.URL != "https://example.com/alpha.git" {
		t.Fatalf("alpha(first-wins) = %+v, want first path & URL", alphaFW)
	}
	// Both alpha (first path = shared/path) and beta (later section path = shared/path) name shared/path; later wins!
	if winner, ok := firstWins.ByPath("shared/path"); !ok || winner.Name != "beta" {
		t.Fatalf("ByPath(shared/path) under first-wins = (%+v, %v), want beta", winner, ok)
	}
	if len(firstWins.Warnings()) != 3 {
		t.Fatalf("warnings(first-wins) = %+v, want 2 duplicates + 1 invalid-ignore", firstWins.Warnings())
	}

	// Malformed settings return config.ErrInvalidConfig.
	badConfigs := [][]byte{
		[]byte("[submodule \"s\"]\n\tpath\n"),
		[]byte("[submodule \"s\"]\n\turl\n"),
		[]byte("[submodule \"s\"]\n\tbranch\n"),
		[]byte("[submodule \"s\"]\n\tignore\n"),
		[]byte("[submodule \"s\"]\n\tupdate\n"),
		[]byte("[submodule \"s\"]\n\tupdate = bogus\n"),
		[]byte("[submodule \"s\"]\n\tfetchRecurseSubmodules = bogus\n"),
		[]byte("[submodule \"s\"]\n\tshallow = bogus\n"),
		[]byte("[submodule \"unterminated\n"),
	}
	for _, bc := range badConfigs {
		if _, err := submodule.ParseDeclarations(bc, submodule.DefaultParseOptions()); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("ParseDeclarations(%q) = %v, want ErrInvalidConfig", string(bc), err)
		}
	}

	// Duplicate-key unsafe entries are NEVER masked by FirstWins skipping or LastWins overwriting!
	dupUnsafe := []byte(`
[submodule "dup-url"]
	path = a
	url = https://example.com/good.git
	url = ./%0ahost=evil/foo.git
[submodule "dup-path"]
	path = -evil-first
	path = safe/second
	url = https://example.com/good.git
[submodule "dup-update"]
	path = c
	url = https://example.com/good.git
	update = !evil
	update = checkout
[submodule "bad-fetch"]
	path = d
	url = https://example.com/good.git
	fetchRecurseSubmodules = unrecognized-historical
	fetchRecurseSubmodules = on-demand
`)
	fwSet, err := submodule.ParseDeclarations(dupUnsafe, submodule.ParseOptions{FirstWins: true})
	if err != nil {
		t.Fatalf("ParseDeclarations(dupUnsafe, FirstWins:true): %v", err)
	}
	if u, _ := fwSet.ByName("dup-url"); u.Safe() || u.Unsafe.Cause != submodule.UnsafeURLNewline {
		t.Fatalf("dup-url under FirstWins = %+v, want UnsafeURLNewline", u)
	}
	if p, _ := fwSet.ByName("dup-path"); p.Safe() || p.Unsafe.Cause != submodule.UnsafeOptionPath {
		t.Fatalf("dup-path under FirstWins = %+v, want UnsafeOptionPath", p)
	}
	if up, _ := fwSet.ByName("dup-update"); up.Safe() || up.Unsafe.Cause != submodule.UnsafeCommandUpdate {
		t.Fatalf("dup-update under FirstWins = %+v, want UnsafeCommandUpdate", up)
	}
	bf, _ := fwSet.ByName("bad-fetch")
	if bf.HasFetchRecurse || bf.FetchRecurse != 0 || bf.RawFetchRecurse != "unrecognized-historical" {
		t.Fatalf("bad-fetch under FirstWins = %+v, want RawFetchRecurse preserved without HasFetchRecurse", bf)
	}
	hasFetchWarn := false
	hasFetchDupWarn := false
	for _, w := range fwSet.Warnings() {
		if w.Kind == submodule.WarnInvalidFetchRecurse && w.Submodule == "bad-fetch" {
			hasFetchWarn = true
		}
		if w.Kind == submodule.WarnDuplicateSetting && w.Submodule == "bad-fetch" && w.Key.Name() == "fetchrecursesubmodules" {
			hasFetchDupWarn = true
		}
	}
	if !hasFetchWarn || !hasFetchDupWarn {
		t.Fatalf("expected both WarnInvalidFetchRecurse and WarnDuplicateSetting on bad-fetch, got %+v", fwSet.Warnings())
	}

	// Under FirstWins: false (without bad-fetch), earlier unsafe path/update overwritten by safe values STILL mark Unsafe!
	dupOverwrite := []byte(`
[submodule "dup-path"]
	path = -evil-first
	path = safe/second
	url = https://example.com/good.git
[submodule "dup-update"]
	path = c
	url = https://example.com/good.git
	update = !evil
	update = checkout
`)
	lwSet, err := submodule.ParseDeclarations(dupOverwrite, submodule.DefaultParseOptions())
	if err != nil {
		t.Fatalf("ParseDeclarations(dupOverwrite, last-wins): %v", err)
	}
	if p, _ := lwSet.ByName("dup-path"); p.Safe() || p.Unsafe.Cause != submodule.UnsafeOptionPath || p.Path != "safe/second" {
		t.Fatalf("dup-path under LastWins = %+v, want UnsafeOptionPath with Path=safe/second", p)
	}
	if up, _ := lwSet.ByName("dup-update"); up.Safe() || up.Unsafe.Cause != submodule.UnsafeCommandUpdate || up.Update.Kind != submodule.UpdateCheckout {
		t.Fatalf("dup-update under LastWins = %+v, want UnsafeCommandUpdate with UpdateCheckout", up)
	}
}

func TestReadDeclarationsFromTreeIndexAndWorkspace(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-declarations",
		"REQ-submodule-pointer-not-link",
	)

	assertPanics(t, func() {
		_, _ = submodule.ReadDeclarationsFromTree(nil, nil, nil)
	})
	assertPanics(t, func() {
		_, _ = submodule.ReadDeclarationsFromIndex(nil, nil, nil)
	})
	assertPanics(t, func() {
		_, _ = submodule.ReadDeclarationsFromWorkspace(nil, nil)
	})

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := submodule.ReadDeclarationsFromTree(cancelledCtx, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Tree cancelled = %v", err)
	}
	if _, err := submodule.ReadDeclarationsFromIndex(cancelledCtx, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Index cancelled = %v", err)
	}
	if _, err := submodule.ReadDeclarationsFromWorkspace(cancelledCtx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Workspace cancelled = %v", err)
	}

	ctx := context.Background()
	if set, err := submodule.ReadDeclarationsFromTree(ctx, nil, nil); err != nil || set.Len() != 0 {
		t.Fatalf("nil tree = (%+v, %v)", set, err)
	}
	if set, err := submodule.ReadDeclarationsFromIndex(ctx, nil, nil); err != nil || set.Len() != 0 {
		t.Fatalf("nil index = (%+v, %v)", set, err)
	}
	if set, err := submodule.ReadDeclarationsFromWorkspace(ctx, nil); err != nil || set.Len() != 0 {
		t.Fatalf("nil workspace = (%+v, %v)", set, err)
	}

	content := "[submodule \"lib\"]\n\tpath = deps/lib\n\tpath = deps/ignored-dup\n\turl = ../lib.git\n"
	objs := newMemObjectStore(object.SHA1)

	// 1. Tree source: absent -> empty; regular/executable -> FirstWins:true; symlink/dir/gitlink -> ErrLifecycleRefused;
	// submodule gitlink elsewhere in tree is NOT followed in objs (REQ-submodule-pointer-not-link).
	emptyTree := mustBuildTree(t, objs, pathBlobSpec{path: "README.md", content: "hi"})
	if set, err := submodule.ReadDeclarationsFromTree(ctx, emptyTree, objs); err != nil || set.Len() != 0 {
		t.Fatalf("tree without .gitmodules = (%+v, %v)", set, err)
	}

	subCommitID, err := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	// Submodule commit ID is intentionally NOT present in objs: reading declarations must never dereference it!
	gmBlob := mustBlob(t, objs, content)
	gmEntry, err := object.NewEntry(".gitmodules", object.ModeRegular, gmBlob)
	if err != nil {
		t.Fatal(err)
	}
	gitlinkEntry, err := object.NewGitlink(object.SHA1, "deps", subCommitID)
	if err != nil {
		t.Fatal(err)
	}
	treeWithGitlink, err := object.NewTree(ctx, object.SHA1, []object.Entry{gmEntry, gitlinkEntry})
	if err != nil {
		t.Fatal(err)
	}
	objs.put(t, treeWithGitlink)
	lazyTree, err := object.NewLazyObject(treeWithGitlink.ID(), object.KindTree, nil, objs)
	if err != nil {
		t.Fatal(err)
	}
	treeSet, err := submodule.ReadDeclarationsFromTree(ctx, lazyTree.(object.Tree), nil)
	if err != nil {
		t.Fatalf("ReadDeclarationsFromTree: %v", err)
	}
	libDecl, ok := treeSet.ByName("lib")
	if !ok || libDecl.Path != "deps/lib" || len(treeSet.Warnings()) != 1 {
		t.Fatalf("tree declaration (FirstWins) = %+v, warnings=%+v", libDecl, treeSet.Warnings())
	}

	// Non-regular .gitmodules modes in tree refused as ErrLifecycleRefused.
	symTree := mustBuildTree(t, objs, pathBlobSpec{path: ".gitmodules", mode: object.ModeSymlink, content: "other"})
	if _, err := submodule.ReadDeclarationsFromTree(ctx, symTree, objs); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("symlink .gitmodules in tree = %v, want ErrLifecycleRefused", err)
	}
	dirTree := mustBuildTree(t, objs, pathBlobSpec{path: ".gitmodules/file", mode: object.ModeRegular, content: content})
	if _, err := submodule.ReadDeclarationsFromTree(ctx, dirTree, objs); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("directory .gitmodules in tree = %v, want ErrLifecycleRefused", err)
	}
	gitlinkGM, err := object.NewGitlink(object.SHA1, ".gitmodules", subCommitID)
	if err != nil {
		t.Fatal(err)
	}
	gitlinkGMTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{gitlinkGM})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.ReadDeclarationsFromTree(ctx, gitlinkGMTree, objs); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("gitlink .gitmodules in tree = %v, want ErrLifecycleRefused", err)
	}

	// 2. Index source: FirstWins:false, unmerged conflict refused, non-regular mode refused.
	idxOK, err := index.NewFromOrderedEntries(object.SHA1, 2, []index.Entry{
		{Path: ".gitmodules", Mode: object.ModeRegular, ID: gmBlob.ID(), Stage: index.StageMerged},
		{Path: "deps/lib", Mode: object.ModeGitlink, ID: subCommitID, Stage: index.StageMerged},
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	idxSet, err := submodule.ReadDeclarationsFromIndex(ctx, index.NewReader(idxOK), objs)
	if err != nil {
		t.Fatalf("ReadDeclarationsFromIndex: %v", err)
	}
	idxDecl, ok := idxSet.ByName("lib")
	if !ok || idxDecl.Path != "deps/ignored-dup" {
		t.Fatalf("index declaration (FirstWins:false) = %+v, want last-wins path", idxDecl)
	}

	idxConflict, err := index.NewFromOrderedEntries(object.SHA1, 2, []index.Entry{
		{Path: ".gitmodules", Mode: object.ModeRegular, ID: gmBlob.ID(), Stage: index.StageOurs},
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.ReadDeclarationsFromIndex(ctx, index.NewReader(idxConflict), objs); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("conflicted .gitmodules in index = %v, want ErrLifecycleRefused", err)
	}

	idxSym, err := index.NewFromOrderedEntries(object.SHA1, 2, []index.Entry{
		{Path: ".gitmodules", Mode: object.ModeSymlink, ID: gmBlob.ID(), Stage: index.StageMerged},
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := submodule.ReadDeclarationsFromIndex(ctx, index.NewReader(idxSym), objs); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("symlink .gitmodules in index = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.ReadDeclarationsFromIndex(ctx, index.NewReader(idxOK), nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil objs in ReadDeclarationsFromIndex = %v, want ErrCapabilityUnavailable", err)
	}
	idxErr := errors.New("index io failure")
	if _, err := submodule.ReadDeclarationsFromIndex(ctx, errIndexReader{format: object.SHA1, err: idxErr}, objs); !errors.Is(err, idxErr) {
		t.Fatalf("index reader error = %v, want %v", err, idxErr)
	}

	// 3. Workspace source: absent -> empty; regular -> FirstWins:false; symlink/dir/other -> ErrLifecycleRefused;
	// transient ErrNoEntry between Lstat and Open retries cleanly.
	ws := mustNewTreeWorkspace(t, object.SHA1)
	if set, err := submodule.ReadDeclarationsFromWorkspace(ctx, ws); err != nil || set.Len() != 0 {
		t.Fatalf("absent workspace .gitmodules = (%+v, %v)", set, err)
	}
	mustWriteWSFile(t, ws, ".gitmodules", content)
	wsSet, err := submodule.ReadDeclarationsFromWorkspace(ctx, ws)
	if err != nil {
		t.Fatalf("ReadDeclarationsFromWorkspace: %v", err)
	}
	if wsDecl, ok := wsSet.ByName("lib"); !ok || wsDecl.Path != "deps/ignored-dup" {
		t.Fatalf("workspace declaration = %+v", wsDecl)
	}

	wsSym := mustNewTreeWorkspace(t, object.SHA1)
	mustSymlinkWS(t, wsSym, ".gitmodules", "target")
	if _, err := submodule.ReadDeclarationsFromWorkspace(ctx, wsSym); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("symlink workspace .gitmodules = %v, want ErrLifecycleRefused", err)
	}
	wsDir := mustNewTreeWorkspace(t, object.SHA1)
	mustMkdirWS(t, wsDir, ".gitmodules")
	if _, err := submodule.ReadDeclarationsFromWorkspace(ctx, wsDir); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("directory workspace .gitmodules = %v, want ErrLifecycleRefused", err)
	}

	spy := newSpyWorkspace(ws)
	openCalls := 0
	spy.openHook = func(_ context.Context, relPath string) (io.ReadCloser, bool, error) {
		if relPath == ".gitmodules" && openCalls == 0 {
			openCalls++
			return nil, true, &worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Path: relPath}
		}
		return nil, false, nil
	}
	if retrySet, err := submodule.ReadDeclarationsFromWorkspace(ctx, spy); err != nil || retrySet.Len() != 1 {
		t.Fatalf("workspace transient ErrNoEntry retry = (%+v, %v)", retrySet, err)
	}
	readBoom := errors.New("disk read error")
	spy.openHook = func(_ context.Context, _ string) (io.ReadCloser, bool, error) {
		return &failingReadCloser{readErr: readBoom}, true, nil
	}
	if _, err := submodule.ReadDeclarationsFromWorkspace(ctx, spy); !errors.Is(err, readBoom) {
		t.Fatalf("workspace read error = %v, want %v", err, readBoom)
	}
}

func TestRapidParseDeclarationsLookupConsistency(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 6).Draw(t, "n")
		var b strings.Builder
		type item struct {
			name string
			path string
		}
		items := make([]item, n)
		for i := range n {
			name := rapid.SampledFrom([]string{"s1", "s2", "s3", "../bad"}).Draw(t, "name")
			p := rapid.SampledFrom([]string{"p/a", "p/b", "-bad"}).Draw(t, "path")
			items[i] = item{name: name, path: p}
			b.WriteString("[submodule \"")
			b.WriteString(name)
			b.WriteString("\"]\n\tpath = ")
			b.WriteString(p)
			b.WriteString("\n\turl = https://example.com/r.git\n")
		}

		set, err := submodule.ParseDeclarations([]byte(b.String()), submodule.DefaultParseOptions())
		if err != nil {
			t.Fatalf("ParseDeclarations failed: %v", err)
		}
		for _, d := range set.Declarations() {
			got, ok := set.ByName(d.Name)
			if !ok || got.Name != d.Name || got.Path != d.Path {
				t.Fatalf("ByName(%q) = (%+v, %v), want %+v", d.Name, got, ok, d)
			}
		}
		// Latest section setting a path must match ByPath under DefaultParseOptions.
		lastWinner := make(map[string]string)
		finalPath := make(map[string]string)
		seq := make(map[string]int)
		for i, it := range items {
			finalPath[it.name] = it.path
			seq[it.name] = i + 1
		}
		bestSeq := make(map[string]int)
		for name, p := range finalPath {
			if seq[name] > bestSeq[p] {
				bestSeq[p] = seq[name]
				lastWinner[p] = name
			}
		}
		for p, wantName := range lastWinner {
			got, ok := set.ByPath(p)
			if !ok || got.Name != wantName {
				t.Fatalf("ByPath(%q) = (%+v, %v), want Name=%q", p, got, ok, wantName)
			}
		}
	})
}

func TestResolveIgnoreModePrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-porcelain-diff-ignore-submodules")

	if got := submodule.ResolveIgnoreMode(0, 0, 0, 0); got != submodule.IgnoreUntracked {
		t.Fatalf("ResolveIgnoreMode(all unset) = %v, want IgnoreUntracked", got)
	}
	if got := submodule.ResolveIgnoreMode(0, 0, 0, submodule.IgnoreDirty); got != submodule.IgnoreDirty {
		t.Fatalf("ResolveIgnoreMode(configured) = %v, want IgnoreDirty", got)
	}
	if got := submodule.ResolveIgnoreMode(0, 0, submodule.IgnoreNone, submodule.IgnoreDirty); got != submodule.IgnoreNone {
		t.Fatalf("ResolveIgnoreMode(declared > configured) = %v, want IgnoreNone", got)
	}
	if got := submodule.ResolveIgnoreMode(0, submodule.IgnoreAll, submodule.IgnoreNone, submodule.IgnoreDirty); got != submodule.IgnoreAll {
		t.Fatalf("ResolveIgnoreMode(perSubmodule > declared) = %v, want IgnoreAll", got)
	}
	if got := submodule.ResolveIgnoreMode(submodule.IgnoreNone, submodule.IgnoreAll, submodule.IgnoreDirty, submodule.IgnoreUntracked); got != submodule.IgnoreNone {
		t.Fatalf("ResolveIgnoreMode(explicit > perSubmodule) = %v, want IgnoreNone", got)
	}
}
