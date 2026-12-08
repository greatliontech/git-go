package submodule_test

import (
	"errors"
	"path"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestValidateConfiguredGitDirAndResolveMapping(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-gitdir-validation",
	)

	validGitDirs := []string{
		".git/modules/sub",
		".git/modules/hippo%2fhooks",
		".git/modules/New Sub",
		"../outside/modules/ext",
		"/abs/common/modules/parent/modules/nested-child",
	}
	for _, gd := range validGitDirs {
		if err := submodule.ValidateConfiguredGitDir("sub", "submodule.sub.gitdir", gd); err != nil {
			t.Fatalf("ValidateConfiguredGitDir(%q) = %v, want nil", gd, err)
		}
	}

	invalidGitDirs := []string{
		"",
		"modules/sub",
		"elsewhere/sub",
		".git/modules/",
		".git/modules/.",
		".git/modules/..",
		".git/modules/hippo/hooks",
		".git/modules/sub\x00bad",
	}
	for _, gd := range invalidGitDirs {
		err := submodule.ValidateConfiguredGitDir("sub", "submodule.sub.gitdir", gd)
		var refErr *submodule.LifecycleRefusedError
		if !errors.Is(err, submodule.ErrLifecycleRefused) || !errors.As(err, &refErr) ||
			refErr.Key != "submodule.sub.gitdir" || refErr.Check != "gitdir-validation" {
			t.Fatalf("ValidateConfiguredGitDir(%q) = %v (%+v), want gitdir-validationLifecycleRefusedError", gd, err, refErr)
		}
	}

	// Main worktree view: leading .git maps to GitDir; relative paths map to WorktreeRoot; no % or ~ expansion.
	mainView := submodule.ViewPaths{
		WorktreeRoot: "/work/main",
		GitDir:       "/work/main/.git",
	}
	got, err := submodule.ResolveGitDirMapping(".git/modules/hippo%2fhooks", mainView)
	if err != nil || got != "/work/main/.git/modules/hippo%2fhooks" {
		t.Fatalf("mainView(.git/modules/hippo%%2fhooks) = (%q, %v)", got, err)
	}
	got, err = submodule.ResolveGitDirMapping("~/literal/%2f/modules/sub", mainView)
	if err != nil || got != "/work/main/~/literal/%2f/modules/sub" {
		t.Fatalf("mainView(literal ~ and %%) = (%q, %v)", got, err)
	}
	got, err = submodule.ResolveGitDirMapping("/abs/external/modules/sub", mainView)
	if err != nil || got != "/abs/external/modules/sub" {
		t.Fatalf("mainView(abs) = (%q, %v)", got, err)
	}
	got, err = submodule.ResolveGitDirMapping(".git", mainView)
	if err != nil || got != "/work/main/.git" {
		t.Fatalf("mainView(.git) = (%q, %v)", got, err)
	}

	// Linked worktree view: leading .git maps to <common>/worktrees/<id> rather than <worktree>/.git file!
	linkedView := submodule.ViewPaths{
		WorktreeRoot: "/work/linked",
		GitDir:       "/work/main/.git/worktrees/linked",
	}
	got, err = submodule.ResolveGitDirMapping(".git/modules/sub", linkedView)
	if err != nil || got != "/work/main/.git/worktrees/linked/modules/sub" {
		t.Fatalf("linkedView(.git/modules/sub) = (%q, %v)", got, err)
	}
	got, err = submodule.ResolveGitDirMapping("../shared/modules/sub", linkedView)
	if err != nil || got != "/work/shared/modules/sub" {
		t.Fatalf("linkedView(../shared/modules/sub) = (%q, %v)", got, err)
	}

	// Bare parent view: resolves relative to StartDir WITHOUT .git component substitution.
	bareView := submodule.ViewPaths{
		StartDir: "/srv/bare.git",
	}
	got, err = submodule.ResolveGitDirMapping(".git/modules/sub", bareView)
	if err != nil || got != "/srv/bare.git/.git/modules/sub" {
		t.Fatalf("bareView(.git/modules/sub) = (%q, %v)", got, err)
	}
	got, err = submodule.ResolveGitDirMapping("modules/sub", bareView)
	if err != nil || got != "/srv/bare.git/modules/sub" {
		t.Fatalf("bareView(modules/sub) = (%q, %v)", got, err)
	}

	// Invalid inputs refused.
	if _, err := submodule.ResolveGitDirMapping("", mainView); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("empty mapping = %v", err)
	}
	if _, err := submodule.ResolveGitDirMapping("a\x00b", mainView); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("NUL mapping = %v", err)
	}
	if _, err := submodule.ResolveGitDirMapping("rel", submodule.ViewPaths{WorktreeRoot: "/w"}); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("missing GitDir = %v", err)
	}
	if _, err := submodule.ResolveGitDirMapping("rel", submodule.ViewPaths{WorktreeRoot: "rel/wt", GitDir: "/w/.git"}); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("relative WorktreeRoot = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.ResolveGitDirMapping("rel", submodule.ViewPaths{WorktreeRoot: "/w", GitDir: "rel/.git"}); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("relative GitDir = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.ResolveGitDirMapping("rel", submodule.ViewPaths{}); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("missing StartDir = %v", err)
	}
	if _, err := submodule.ResolveGitDirMapping("rel", submodule.ViewPaths{StartDir: "rel/bare.git"}); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("relative StartDir = %v, want ErrLifecycleRefused", err)
	}
}

func TestDefaultGitDirCandidatesAndSelection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-gitdir-default",
		"REQ-submodule-gitdir-case-selection",
	)

	if _, err := submodule.DefaultGitDirCandidates("../evil", object.SHA1); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("unsafe name = %v, want ErrUnsafeDeclaration", err)
	}
	for _, badKeyName := range []string{"a\x00b", "a\nb"} {
		if _, err := submodule.DefaultGitDirCandidates(badKeyName, object.SHA1); !errors.Is(err, submodule.ErrLifecycleRefused) {
			t.Fatalf("DefaultGitDirCandidates(%q) = %v, want ErrLifecycleRefused", badKeyName, err)
		}
		if _, _, err := submodule.SelectDefaultGitDir(badKeyName, object.SHA1, submodule.CandidateState{}, nil); !errors.Is(err, submodule.ErrLifecycleRefused) {
			t.Fatalf("SelectDefaultGitDir(%q) = %v, want ErrLifecycleRefused", badKeyName, err)
		}
	}
	if _, err := submodule.DefaultGitDirCandidates("ok", object.Format(0)); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("invalid format = %v, want ErrLifecycleRefused", err)
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		cands, err := submodule.DefaultGitDirCandidates("Foo/Bar", format)
		if err != nil {
			t.Fatalf("DefaultGitDirCandidates(%v): %v", format, err)
		}
		// Plain "Foo/Bar" is filtered out because it contains '/', leaving:
		// encStd, encFold, 16 numbered pairs ("-1".."-16"), and the blob hash = 35 distinct candidates.
		if len(cands) != 35 {
			t.Fatalf("len(cands) = %d, want 35: %v", len(cands), cands)
		}
		if cands[0] != "Foo%2fBar" || cands[1] != "%46oo%2f%42ar" ||
			cands[2] != "Foo%2fBar-1" || cands[3] != "%46oo%2f%42ar-1" ||
			cands[32] != "Foo%2fBar-16" || cands[33] != "%46oo%2f%42ar-16" {
			t.Fatalf("unexpected candidate sequence: %v", cands)
		}
		if len(cands[34]) != format.HexSize() {
			t.Fatalf("hash fallback len = %d, want %d (%q)", len(cands[34]), format.HexSize(), cands[34])
		}
	}

	// Lowercase plain name deduplicates identical encoded forms.
	plainCands, err := submodule.DefaultGitDirCandidates("sub", object.SHA1)
	if err != nil {
		t.Fatalf("DefaultGitDirCandidates(sub): %v", err)
	}
	if len(plainCands) != 18 || plainCands[0] != "sub" || plainCands[1] != "sub-1" || plainCands[16] != "sub-16" {
		t.Fatalf("plainCands = %v", plainCands)
	}

	// Nested slash name skips invalid plain "hippo/hooks" and selects "hippo%2fhooks".
	leaf, mapping, err := submodule.SelectDefaultGitDir("hippo/hooks", object.SHA1, submodule.CandidateState{
		ExistingMappings:    map[string]string{"hippo": ".git/modules/hippo"},
		ExistingModuleRepos: []string{"hippo"},
	}, nil)
	if err != nil || leaf != "hippo%2fhooks" || mapping != ".git/modules/hippo%2fhooks" {
		t.Fatalf("hippo/hooks = (%q, %q, %v)", leaf, mapping, err)
	}

	// Previously encoded collision: "nested/sub" took "nested%2fsub", so "nested%2fsub" selects "nested%252fsub".
	leaf, mapping, err = submodule.SelectDefaultGitDir("nested%2fsub", object.SHA1, submodule.CandidateState{
		ExistingMappings: map[string]string{"nested/sub": ".git/modules/nested%2fsub"},
	}, nil)
	if err != nil || leaf != "nested%252fsub" || mapping != ".git/modules/nested%252fsub" {
		t.Fatalf("nested%%2fsub = (%q, %q, %v)", leaf, mapping, err)
	}

	// Dot name skips "." and selects ".-1".
	leaf, mapping, err = submodule.SelectDefaultGitDir(".", object.SHA1, submodule.CandidateState{}, nil)
	if err != nil || leaf != ".-1" || mapping != ".git/modules/.-1" {
		t.Fatalf("dot name = (%q, %q, %v), want (.-1, .git/modules/.-1, nil)", leaf, mapping, err)
	}

	// Case-folding sequence: folding, FoldinG, FOO, foo, foobar, foo%42ar, fooBar.
	mappings := make(map[string]string)
	var siblings []string
	var repos []string
	addFolded := func(subName string) string {
		t.Helper()
		gotLeaf, gotMap, sErr := submodule.SelectDefaultGitDir(subName, object.SHA1, submodule.CandidateState{
			SiblingModuleEntries: siblings,
			ExistingMappings:     mappings,
			ExistingModuleRepos:  repos,
			CaseFold:             true,
		}, nil)
		if sErr != nil {
			t.Fatalf("SelectDefaultGitDir(%q): %v", subName, sErr)
		}
		mappings[subName] = gotMap
		siblings = append(siblings, gotLeaf)
		repos = append(repos, gotLeaf)
		return gotLeaf
	}

	for _, wantPair := range []struct {
		subName  string
		wantLeaf string
	}{
		{"folding", "folding"},
		{"FoldinG", "%46oldin%47"},
		{"FOO", "FOO"},
		{"foo", "foo-1"},
		{"foobar", "foobar"},
		{"foo%42ar", "foo%42ar"},
		{"fooBar", "fooBar-1"},
	} {
		if gotLeaf := addFolded(wantPair.subName); gotLeaf != wantPair.wantLeaf {
			t.Fatalf("case-folding %q = %q, want %q", wantPair.subName, gotLeaf, wantPair.wantLeaf)
		}
	}

	// Case-folding sibling checks compare each candidate leaf directly:
	// 1. Legacy sibling directory on disk without ExistingMappings.
	leaf, _, err = submodule.SelectDefaultGitDir("FoldinG", object.SHA1, submodule.CandidateState{
		SiblingModuleEntries: []string{"folding"},
		CaseFold:             true,
	}, nil)
	if err != nil || leaf != "%46oldin%47" {
		t.Fatalf("legacy sibling case-folding FoldinG = (%q, %v), want %%46oldin%%47", leaf, err)
	}
	// 2. Inverse non-false-rejection: same-case encoded candidate "%46oldin%47" is NOT
	// rejected merely because plain "FoldinG" had differently-cased sibling "folding".
	leaf, _, err = submodule.SelectDefaultGitDir("FoldinG", object.SHA1, submodule.CandidateState{
		SiblingModuleEntries: []string{"folding", "%46oldin%47"},
		ExistingModuleRepos:  []string{"folding", "%46oldin%47"},
		CaseFold:             true,
	}, nil)
	if err != nil || leaf != "%46oldin%47" {
		t.Fatalf("same-case reuse %%46oldin%%47 = (%q, %v), want %%46oldin%%47", leaf, err)
	}
	// 3. Nested slash name rejects differently-cased encoded sibling "foo%2fbar".
	leaf, _, err = submodule.SelectDefaultGitDir("Foo/Bar", object.SHA1, submodule.CandidateState{
		SiblingModuleEntries: []string{"foo%2fbar"},
		ExistingModuleRepos:  []string{"foo%2fbar"},
		CaseFold:             true,
	}, nil)
	if err != nil || leaf != "%46oo%2f%42ar" {
		t.Fatalf("nested slash case-folding Foo/Bar = (%q, %v), want %%46oo%%2f%%42ar", leaf, err)
	}
	// 4. Numbered suffix rejects differently-cased sibling "foo-1".
	leaf, _, err = submodule.SelectDefaultGitDir("Foo", object.SHA1, submodule.CandidateState{
		ExistingMappings: map[string]string{
			"a": ".git/modules/Foo",
			"b": ".git/modules/%46oo",
		},
		SiblingModuleEntries: []string{"foo-1"},
		ExistingModuleRepos:  []string{"foo-1"},
		CaseFold:             true,
	}, nil)
	if err != nil || leaf != "%46oo-1" {
		t.Fatalf("numbered suffix case-folding Foo = (%q, %v), want %%46oo-1", leaf, err)
	}

	// Exhausting all non-hash candidates falls back to the final blob-hash candidate.
	allNonHashTaken := make(map[string]string)
	fooCands, err := submodule.DefaultGitDirCandidates("Foo", object.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	lastIdx := len(fooCands) - 1
	for i := range lastIdx {
		allNonHashTaken["other-"+string(rune('a'+i%26))+"-"+string(rune('0'+i/26))] = ".git/modules/" + fooCands[i]
	}
	leaf, _, err = submodule.SelectDefaultGitDir("Foo", object.SHA256, submodule.CandidateState{
		ExistingMappings: allNonHashTaken,
		CaseFold:         true,
	}, nil)
	if err != nil || leaf != fooCands[lastIdx] {
		t.Fatalf("non-hash exhaustion fallback = (%q, %v), want %q", leaf, err, fooCands[lastIdx])
	}

	// Exhausting all candidates including hash fails with ErrLifecycleRefused.
	allNonHashTaken["other-hash"] = ".git/modules/" + fooCands[lastIdx]
	if _, _, err := submodule.SelectDefaultGitDir("Foo", object.SHA256, submodule.CandidateState{
		ExistingMappings: allNonHashTaken,
		CaseFold:         true,
	}, nil); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("full candidate exhaustion = %v, want ErrLifecycleRefused", err)
	}

	// Custom GitDirNamer seam: invalid single-component leaves (including nested "/modules/"),
	// duplicate-leaf deduplication, CaseFold sibling check, error propagation, nil namer default,
	// and typed-nil GitDirNamerFunc behavior.
	var customChecked []string
	customNamer := submodule.GitDirNamerFunc(func(name string, _ object.Format) ([]string, error) {
		return []string{
			"",
			".",
			"..",
			"a/b",
			"nested/modules/leaf",
			"bad\x00leaf",
			"MyLeaf",
			"custom-" + name + "-a",
			"custom-" + name + "-a",
			"custom-" + name + "-b",
		}, nil
	})
	leaf, mapping, err = submodule.SelectGitDir("mod", object.SHA1, submodule.CandidateState{
		SiblingModuleEntries: []string{"myleaf"},
		ExistingModuleRepos:  []string{"myleaf"},
		CaseFold:             true,
	}, customNamer, submodule.CandidateCheckFunc(func(cand, _ string) error {
		customChecked = append(customChecked, cand)
		if cand == "custom-mod-a" {
			return &submodule.OverlapError{Submodule: "mod", Candidate: cand}
		}
		return nil
	}))
	if err != nil || leaf != "custom-mod-b" || mapping != ".git/modules/custom-mod-b" {
		t.Fatalf("SelectGitDir(customNamer) = (%q, %q, %v)", leaf, mapping, err)
	}
	if len(customChecked) != 2 || customChecked[0] != "custom-mod-a" || customChecked[1] != "custom-mod-b" {
		t.Fatalf("customNamer extra checks = %v, want [custom-mod-a custom-mod-b] (deduplicated & invalid/case-conflicting filtered)", customChecked)
	}
	namerBoom := errors.New("namer failure")
	if _, _, err := submodule.SelectGitDir("mod", object.SHA1, submodule.CandidateState{}, submodule.GitDirNamerFunc(func(string, object.Format) ([]string, error) {
		return nil, namerBoom
	}), nil); !errors.Is(err, namerBoom) {
		t.Fatalf("SelectGitDir(namer error) = %v, want %v", err, namerBoom)
	}
	leaf, mapping, err = submodule.SelectGitDir("mod", object.SHA1, submodule.CandidateState{}, nil, nil)
	if err != nil || leaf != "mod" || mapping != ".git/modules/mod" {
		t.Fatalf("SelectGitDir(nil namer) = (%q, %q, %v)", leaf, mapping, err)
	}
	var nilNamer submodule.GitDirNamerFunc
	if _, _, err := submodule.SelectGitDir("mod", object.SHA1, submodule.CandidateState{}, nilNamer, nil); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("SelectGitDir(typed-nil GitDirNamerFunc) = %v, want ErrLifecycleRefused", err)
	}

	// CandidateCheckFunc nil guard and non-refusal error propagation.
	var nilCheck submodule.CandidateCheckFunc
	if err := nilCheck.CheckCandidate("sub", ".git/modules/sub"); err != nil {
		t.Fatalf("nil CandidateCheckFunc = %v, want nil", err)
	}
	leaf, _, err = submodule.SelectDefaultGitDir("sub", object.SHA1, submodule.CandidateState{}, nilCheck)
	if err != nil || leaf != "sub" {
		t.Fatalf("SelectDefaultGitDir with typed-nil CandidateCheckFunc = (%q, %v)", leaf, err)
	}

	fatalBoom := errors.New("unexpected storage error")
	_, _, err = submodule.SelectDefaultGitDir("sub", object.SHA1, submodule.CandidateState{},
		submodule.CandidateCheckFunc(func(cand, _ string) error {
			if cand == "sub" {
				return &submodule.OverlapError{Submodule: "sub", Candidate: cand}
			}
			return fatalBoom
		}),
	)
	if !errors.Is(err, fatalBoom) {
		t.Fatalf("extra fatal error = %v, want %v", err, fatalBoom)
	}

	// View-resolved collision space: absolute, relative, and "../" aliases in ExistingMappings
	// all collide with candidate ".git/modules/<leaf>" when CandidateState.View is populated!
	aliasView := submodule.ViewPaths{
		WorktreeRoot: "/work/repo",
		GitDir:       "/work/repo/.git",
	}
	leaf, mapping, err = submodule.SelectDefaultGitDir("sub", object.SHA1, submodule.CandidateState{
		View: aliasView,
		ExistingMappings: map[string]string{
			"abs": "/work/repo/.git/modules/sub",
			"rel": "./.git/modules/sub-1",
			"up":  "../repo/.git/modules/sub-2",
		},
	}, nil)
	if err != nil || leaf != "sub-3" || mapping != ".git/modules/sub-3" {
		t.Fatalf("view alias collision selection = (%q, %q, %v), want (sub-3, .git/modules/sub-3, nil)", leaf, mapping, err)
	}

	// Invalid or bare ViewPaths on CandidateState fails upfront with ErrLifecycleRefused.
	if _, _, err := submodule.SelectDefaultGitDir("sub", object.SHA1, submodule.CandidateState{
		View: submodule.ViewPaths{WorktreeRoot: "relative/wt", GitDir: "/work/repo/.git"},
	}, nil); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("invalid CandidateState.View = %v, want ErrLifecycleRefused", err)
	}
	if _, _, err := submodule.SelectDefaultGitDir("sub", object.SHA1, submodule.CandidateState{
		View: submodule.ViewPaths{StartDir: "/srv/bare.git"},
	}, nil); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("bare CandidateState.View = %v, want ErrLifecycleRefused", err)
	}

	// Case-folding uses ASCII-only folding: non-ASCII Unicode fold-mates ("\u017f", "\u212a") stay distinct.
	leaf, _, err = submodule.SelectDefaultGitDir("sub_s", object.SHA1, submodule.CandidateState{
		SiblingModuleEntries: []string{"sub_\u017f"},
		ExistingMappings:     map[string]string{"other": ".git/modules/sub_\u017f"},
		ExistingModuleRepos:  []string{"sub_\u017f/child"},
		CaseFold:             true,
	}, nil)
	if err != nil || leaf != "sub_s" {
		t.Fatalf("non-ASCII fold-mate unexpectedly folded: (%q, %v), want (sub_s, nil)", leaf, err)
	}
	if err := submodule.CheckMappingCollision("a", "/g/modules/sub_\u212a", map[string]string{"b": "/g/modules/sub_k"}, true); err != nil {
		t.Fatalf("CheckMappingCollision folded Kelvin sign: %v", err)
	}
	if err := submodule.CheckModuleAreaOverlap("a", "sub_\u017f/child", []string{"sub_s"}, true); err != nil {
		t.Fatalf("CheckModuleAreaOverlap folded long-s: %v", err)
	}
}

func TestModuleAreaOverlapCollisionAndAbsorbedLinks(t *testing.T) {
	t.Parallel()

	// Bidirectional overlap in modules/: "hippo" vs "hippo/hooks" in both orders, and case-folded "HIPPO/hooks".
	if err := submodule.CheckModuleAreaOverlap("hippo/hooks", "hippo/hooks", []string{"hippo"}, false); !errors.Is(err, submodule.ErrOverlap) {
		t.Fatalf("descendant overlap = %v, want ErrOverlap", err)
	}
	if err := submodule.CheckModuleAreaOverlap("hippo", "hippo", []string{"hippo/hooks"}, false); !errors.Is(err, submodule.ErrOverlap) {
		t.Fatalf("ancestor overlap = %v, want ErrOverlap", err)
	}
	if err := submodule.CheckModuleAreaOverlap("HIPPO/hooks", "HIPPO/hooks", []string{"hippo"}, false); err != nil {
		t.Fatalf("case-sensitive distinct prefix = %v, want nil", err)
	}
	if err := submodule.CheckModuleAreaOverlap("HIPPO/hooks", "HIPPO/hooks", []string{"hippo"}, true); !errors.Is(err, submodule.ErrOverlap) {
		t.Fatalf("case-folding prefix = %v, want ErrOverlap", err)
	}
	// Prefix without component boundary ("hippo-2" vs "hippo") is NOT an overlap.
	if err := submodule.CheckModuleAreaOverlap("hippo-2", "hippo-2", []string{"hippo"}, true); err != nil {
		t.Fatalf("sibling hippo-2 = %v, want nil", err)
	}
	// Equal-byte-length non-ASCII Unicode case pairs ("Σ" vs "σ") are NOT folded under ASCII case-folding.
	if err := submodule.CheckModuleAreaOverlap("sub_\u03c3/child", "sub_\u03c3/child", []string{"sub_\u03a3"}, true); err != nil {
		t.Fatalf("non-ASCII Greek sigma pair unexpectedly folded as overlap: %v", err)
	}
	if err := submodule.CheckModuleAreaOverlap("sub", "../bad", nil, false); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("invalid module rel path = %v, want ErrLifecycleRefused", err)
	}

	// CheckMappingCollision ignores self, detects exact and case-folded collisions deterministically.
	otherMappings := map[string]string{
		"self":  "/repo/.git/modules/self",
		"other": "/repo/.git/modules/Shared",
	}
	if err := submodule.CheckMappingCollision("self", "/repo/.git/modules/self", otherMappings, true); err != nil {
		t.Fatalf("self mapping = %v, want nil", err)
	}
	if err := submodule.CheckMappingCollision("new", "/repo/.git/modules/shared", otherMappings, false); err != nil {
		t.Fatalf("case-sensitive non-collision = %v, want nil", err)
	}
	var ovErr *submodule.OverlapError
	err := submodule.CheckMappingCollision("new", "/repo/.git/modules/shared", otherMappings, true)
	if !errors.Is(err, submodule.ErrOverlap) || !errors.As(err, &ovErr) || ovErr.ConflictingSubmodule != "other" {
		t.Fatalf("case-folded collision = %v (%+v), want OverlapError against 'other'", err, ovErr)
	}

	// FormatAbsorbedLinks exact bytes and error precedence.
	gf, cw, err := submodule.FormatAbsorbedLinks("/repo", "submod", "/repo/.git/modules/submod")
	if err != nil || string(gf) != "gitdir: ../.git/modules/submod\n" || cw != "../../../submod" {
		t.Fatalf("FormatAbsorbedLinks(submod) = (%q, %q, %v)", string(gf), cw, err)
	}
	gf, cw, err = submodule.FormatAbsorbedLinks("/repo", "a/b/c", "/repo/.git/modules/a%2fb%2fc")
	if err != nil || string(gf) != "gitdir: ../../../.git/modules/a%2fb%2fc\n" || cw != "../../../a/b/c" {
		t.Fatalf("FormatAbsorbedLinks(a/b/c) = (%q, %q, %v)", string(gf), cw, err)
	}

	if _, _, err := submodule.FormatAbsorbedLinks("rel", "-option", "rel"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("FormatAbsorbedLinks(-option) = %v, want ErrUnsafeDeclaration ahead of path checks", err)
	}
	if _, _, err := submodule.FormatAbsorbedLinks("/repo", "../escape", "/repo/.git/modules/s"); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("FormatAbsorbedLinks(../escape) = %v, want ErrLifecycleRefused", err)
	}
	if _, _, err := submodule.FormatAbsorbedLinks("rel/root", "sub", "/repo/.git/modules/sub"); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("relative worktreeRoot = %v, want ErrLifecycleRefused", err)
	}
	if _, _, err := submodule.FormatAbsorbedLinks("/repo", "sub", "rel/gitdir"); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("relative subGitDir = %v, want ErrLifecycleRefused", err)
	}
	if _, _, err := submodule.FormatAbsorbedLinks("/repo", "sub", "/repo/sub"); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("identical worktree and gitdir = %v, want ErrLifecycleRefused", err)
	}
}

func TestRapidAbsorbedLinksInverseAndCandidateSelection(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		rootSegs := rapid.SliceOfN(rapid.SampledFrom([]string{"srv", "work", "proj", "wt1"}), 1, 4).Draw(t, "rootSegs")
		subSegs := rapid.SliceOfN(rapid.SampledFrom([]string{"deps", "sub", "inner", "pkg"}), 1, 4).Draw(t, "subSegs")
		gitSegs := rapid.SliceOfN(rapid.SampledFrom([]string{".git", "worktrees", "modules", "leaf%2f1"}), 2, 5).Draw(t, "gitSegs")

		worktreeRoot := "/" + strings.Join(rootSegs, "/")
		subPath := strings.Join(subSegs, "/")
		subGitDir := "/" + strings.Join(append(slicesClone(rootSegs[:1]), gitSegs...), "/")
		childWT := path.Clean(worktreeRoot + "/" + subPath)
		if childWT == path.Clean(subGitDir) {
			return
		}

		gf, coreWT, err := submodule.FormatAbsorbedLinks(worktreeRoot, subPath, subGitDir)
		if err != nil {
			t.Fatalf("FormatAbsorbedLinks(%q, %q, %q): %v", worktreeRoot, subPath, subGitDir, err)
		}
		if !strings.HasPrefix(string(gf), "gitdir: ") || !strings.HasSuffix(string(gf), "\n") {
			t.Fatalf("malformed gitfile %q", string(gf))
		}
		relToGit := strings.TrimSuffix(strings.TrimPrefix(string(gf), "gitdir: "), "\n")

		resolvedGit := path.Clean(childWT + "/" + relToGit)
		resolvedWT := path.Clean(path.Clean(subGitDir) + "/" + coreWT)
		if resolvedGit != path.Clean(subGitDir) {
			t.Fatalf("gitfile resolved to %q, want %q", resolvedGit, path.Clean(subGitDir))
		}
		if resolvedWT != childWT {
			t.Fatalf("core.worktree resolved to %q, want %q", resolvedWT, childWT)
		}
	})

	rapid.Check(t, func(t *rapid.T) {
		name := rapid.SampledFrom([]string{"sub", "a/b", "Upper/Case", "foo%2fbar", "."}).Draw(t, "name")
		takenCount := rapid.IntRange(0, 12).Draw(t, "takenCount")
		cands, err := submodule.DefaultGitDirCandidates(name, object.SHA1)
		if err != nil {
			t.Fatalf("DefaultGitDirCandidates(%q): %v", name, err)
		}
		existing := make(map[string]string, takenCount)
		for i := range takenCount {
			existing["taken-"+string(rune('a'+i))] = ".git/modules/" + cands[i]
		}
		leaf, mapping, err := submodule.SelectDefaultGitDir(name, object.SHA1, submodule.CandidateState{
			ExistingMappings: existing,
			CaseFold:         true,
		}, nil)
		if err != nil {
			t.Fatalf("SelectDefaultGitDir(%q, taken=%d): %v", name, takenCount, err)
		}
		if err := submodule.ValidateConfiguredGitDir(name, "submodule."+name+".gitdir", mapping); err != nil {
			t.Fatalf("selected mapping %q failed ValidateConfiguredGitDir: %v", mapping, err)
		}
		if err := submodule.CheckMappingCollision(name, mapping, existing, true); err != nil {
			t.Fatalf("selected leaf %q collided with existing mappings: %v", leaf, err)
		}
	})
}

func slicesClone(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func TestResolveGitDirMappingWindowsDrivePaths(t *testing.T) {
	t.Parallel()

	view := submodule.ViewPaths{
		WorktreeRoot: "/C:/work/super",
		GitDir:       "/C:/work/super/.git",
	}
	for _, tc := range []struct {
		mapping string
		want    string
	}{
		{`C:/ext/modules/sub`, "/C:/ext/modules/sub"},
		{`C:\ext\modules\sub`, "/C:/ext/modules/sub"},
		{`C:/ext/../other/sub`, "/C:/other/sub"},
		{`C:/ext/../../other`, "/C:/other"},
		{`C:/`, "/C:/"},
		{`c:/modules/sub`, "/c:/modules/sub"},
	} {
		got, err := submodule.ResolveGitDirMapping(tc.mapping, view)
		if err != nil {
			t.Fatalf("ResolveGitDirMapping(%q): %v", tc.mapping, err)
		}
		if got != tc.want {
			t.Fatalf("ResolveGitDirMapping(%q) = %q, want %q", tc.mapping, got, tc.want)
		}
	}

	// ValidateConfiguredGitDir must reject backslashes in the leaf after "/modules/"
	// so Windows backslash normalization cannot traverse outside /modules/<leaf>.
	for _, bad := range []string{
		`C:/repo/.git/modules/x\..\..\hooks`,
		`C:/ext/modules/a\b`,
		`C:/ext/modules/sub\`,
	} {
		if err := submodule.ValidateConfiguredGitDir("sub", "submodule.sub.gitdir", bad); !errors.Is(err, submodule.ErrLifecycleRefused) {
			t.Fatalf("ValidateConfiguredGitDir(%q) = %v, want ErrLifecycleRefused", bad, err)
		}
	}
}
