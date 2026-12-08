package fsio_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestIsPathWithinRootAndStrictDescendantRootBoundary(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-boundary-confinement")
	t.Parallel()

	sep := string(filepath.Separator)
	// Filesystem root "/" (or "\" on Windows) must NOT reject descendants due to "//".
	if !fsio.IsPathWithinRoot(sep, sep) {
		t.Fatalf("IsPathWithinRoot(%q, %q) = false, want true", sep, sep)
	}
	if fsio.IsStrictDescendant(sep, sep) {
		t.Fatalf("IsStrictDescendant(%q, %q) = true, want false", sep, sep)
	}
	childAtRoot := filepath.Join(sep, "tmp", "repo", "refs")
	if !fsio.IsPathWithinRoot(childAtRoot, sep) || !fsio.IsStrictDescendant(childAtRoot, sep) {
		t.Fatalf("root boundary %q rejected descendant %q", sep, childAtRoot)
	}

	if !fsio.IsStrictSlashDescendant("/tmp/repo", "/") || fsio.IsStrictSlashDescendant("/", "/") {
		t.Fatal("IsStrictSlashDescendant root '/' handling mismatch")
	}
	if !fsio.IsStrictSlashDescendant("///tmp/repo", "/") {
		t.Fatal("IsStrictSlashDescendant triple-slash POSIX root handling mismatch")
	}
	if !fsio.IsStrictSlashDescendant("/srv/repos/a", "/srv/repos") || fsio.IsStrictSlashDescendant("/srv/repos2", "/srv/repos") {
		t.Fatal("IsStrictSlashDescendant sibling-prefix boundary mismatch")
	}
	if fsio.IsStrictSlashDescendant("/foo/", "/foo") || !fsio.IsStrictSlashDescendant("/foo/bar/", "/foo/") {
		t.Fatal("IsStrictSlashDescendant trailing-slash normalization mismatch")
	}
	if !fsio.IsStrictSlashDescendant("//server/share/repo", "//server/share") ||
		fsio.IsStrictSlashDescendant("//server/share", "//server/share") ||
		fsio.IsStrictSlashDescendant("//serverB/share/repo", "//server/share") ||
		fsio.IsStrictSlashDescendant("//server/share", "/") ||
		fsio.IsStrictSlashDescendant("//server/share", "//") {
		t.Fatal("IsStrictSlashDescendant UNC share boundary mismatch")
	}
	if !fsio.IsStrictSlashDescendant("C:/repos/app", "C:/") ||
		fsio.IsStrictSlashDescendant("C:/", "C:/") ||
		fsio.IsStrictSlashDescendant("D:/repos/app", "C:/") ||
		fsio.IsStrictSlashDescendant("C:/repos/app", ".") ||
		fsio.IsStrictSlashDescendant("C:rel/app", "C:/") {
		t.Fatal("IsStrictSlashDescendant Windows drive boundary mismatch")
	}

	// Relative "." root boundary handling across native and slash helpers.
	if !fsio.IsPathWithinRoot(".", ".") || fsio.IsStrictDescendant(".", ".") || fsio.IsStrictSlashDescendant(".", ".") {
		t.Fatal("relative '.' self-root mismatch")
	}
	if !fsio.IsPathWithinRoot(filepath.Join("sub", "a"), ".") ||
		!fsio.IsStrictDescendant(filepath.Join("sub", "a"), ".") ||
		!fsio.IsStrictSlashDescendant("sub/a", ".") {
		t.Fatal("relative descendant under '.' rejected")
	}
	for _, outsideRel := range []string{"..", filepath.Join("..", "sib"), filepath.Join(sep, "abs")} {
		if fsio.IsPathWithinRoot(outsideRel, ".") || fsio.IsStrictDescendant(outsideRel, ".") {
			t.Fatalf("relative '.' root admitted escaping path %q", outsideRel)
		}
	}
	for _, outsideSlash := range []string{"..", "../sib", "/abs"} {
		if fsio.IsStrictSlashDescendant(outsideSlash, ".") {
			t.Fatalf("IsStrictSlashDescendant(_, '.') admitted %q", outsideSlash)
		}
	}

	repo := filepath.Join(sep, "srv", "repo")
	sibling := filepath.Join(sep, "srv", "repo-other")
	desc := filepath.Join(repo, "refs", "heads", "main")
	if !fsio.IsPathWithinRoot(repo, repo) || fsio.IsStrictDescendant(repo, repo) {
		t.Fatal("exact root equality mismatch")
	}
	if !fsio.IsPathWithinRoot(desc, repo) || !fsio.IsStrictDescendant(desc, repo) {
		t.Fatal("descendant within repo rejected")
	}
	if fsio.IsPathWithinRoot(sibling, repo) || fsio.IsStrictDescendant(sibling, repo) {
		t.Fatal("sibling sharing string prefix must be rejected")
	}
	if fsio.IsPathWithinRoot("", repo) || fsio.IsPathWithinRoot(desc, "") {
		t.Fatal("empty candidate or root must be rejected")
	}
}

func TestResolveWithinRootsAndSymlinkBounds(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-boundary-confinement")
	t.Parallel()

	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(allowed, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	canonAllowed := fsio.CanonicalizeBestEffort(allowed)
	rawRoots := []string{allowed}
	canonRoots := []string{canonAllowed}

	// 1. Symlink pointing inside allowed root succeeds, including missing leaf.
	inLink := filepath.Join(allowed, "in-link")
	if err := os.Symlink(filepath.Join("sub", "missing.cfg"), inLink); err != nil {
		t.Fatal(err)
	}
	got, within, err := fsio.ResolveWithinRoots(inLink, rawRoots, canonRoots)
	if err != nil || !within || got != filepath.Join(canonAllowed, "sub", "missing.cfg") {
		t.Fatalf("ResolveWithinRoots(in-link) = (%q, %v, %v)", got, within, err)
	}

	// 2. Symlink escaping outside allowed root reports within=false without error.
	escLink := filepath.Join(allowed, "escape")
	if err := os.Symlink(filepath.Join("..", "outside", "secret"), escLink); err != nil {
		t.Fatal(err)
	}
	if _, within, err := fsio.ResolveWithinRoots(escLink, rawRoots, canonRoots); err != nil || within {
		t.Fatalf("ResolveWithinRoots(escape) = (within=%v, err=%v), want (false, nil)", within, err)
	}

	// 2b. Uncleaned ".." after a symlink MUST expand the symlink before "..":
	//     - sublink -> outside: sublink/../sub/x escapes via outside and is rejected (within=false).
	//     - nested-link -> a/b: nested-link/../real.cfg resolves to allowed/a/real.cfg.
	//     - bounce -> ../outside/../allowed/sub/missing.cfg: intermediate hop outside allowed is rejected.
	outDirLink := filepath.Join(allowed, "sublink")
	if err := os.Symlink(outside, outDirLink); err != nil {
		t.Fatal(err)
	}
	rawDotDotEscape := allowed + string(filepath.Separator) + "sublink" + string(filepath.Separator) + ".." + string(filepath.Separator) + "sub"
	if _, within, err := fsio.ResolveWithinRoots(rawDotDotEscape, rawRoots, canonRoots); err != nil || within {
		t.Fatalf("ResolveWithinRoots(sublink/../sub) = (within=%v, err=%v), want (false, nil)", within, err)
	}

	if err := os.MkdirAll(filepath.Join(allowed, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	nestedLink := filepath.Join(allowed, "nested-link")
	if err := os.Symlink(filepath.Join("a", "b"), nestedLink); err != nil {
		t.Fatal(err)
	}
	rawNestedDotDot := allowed + string(filepath.Separator) + "nested-link" + string(filepath.Separator) + ".." + string(filepath.Separator) + "real.cfg"
	got, within, err = fsio.ResolveWithinRoots(rawNestedDotDot, rawRoots, canonRoots)
	if err != nil || !within || got != filepath.Join(canonAllowed, "a", "real.cfg") {
		t.Fatalf("ResolveWithinRoots(nested-link/../real.cfg) = (%q, %v, %v)", got, within, err)
	}

	bounceLink := filepath.Join(allowed, "bounce")
	if err := os.Symlink(filepath.Join("..", "outside", "..", "allowed", "sub", "missing.cfg"), bounceLink); err != nil {
		t.Fatal(err)
	}
	if _, within, err := fsio.ResolveWithinRoots(bounceLink, rawRoots, canonRoots); err != nil || within {
		t.Fatalf("ResolveWithinRoots(bounce) = (within=%v, err=%v), want (false, nil)", within, err)
	}

	// Virtual tail after missing or regular-file component must not collapse onto existing sibling,
	// and must still reject virtual ".." escapes above canonRoots.
	existingSibling := filepath.Join(allowed, "sub", "real.txt")
	if err := os.WriteFile(existingSibling, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	missingTail := allowed + string(filepath.Separator) + "no-such-dir" + string(filepath.Separator) + ".." + string(filepath.Separator) + "sub" + string(filepath.Separator) + "real.txt"
	gotMissingTail, within, err := fsio.ResolveWithinRoots(missingTail, rawRoots, canonRoots)
	if err != nil || !within || gotMissingTail == filepath.Join(canonAllowed, "sub", "real.txt") {
		t.Fatalf("ResolveWithinRoots(missing/../sub/real.txt) collapsed missing dir: (%q, %v, %v)", gotMissingTail, within, err)
	}
	fileTail := existingSibling + string(filepath.Separator) + ".." + string(filepath.Separator) + "real.txt"
	gotFileTail, within, err := fsio.ResolveWithinRoots(fileTail, rawRoots, canonRoots)
	if err != nil || !within || gotFileTail == filepath.Join(canonAllowed, "sub", "real.txt") {
		t.Fatalf("ResolveWithinRoots(regfile/../real.txt) collapsed regular file: (%q, %v, %v)", gotFileTail, within, err)
	}
	virtualEscape := allowed + string(filepath.Separator) + "no-such-dir" + string(filepath.Separator) + ".." + string(filepath.Separator) + ".." + string(filepath.Separator) + "outside"
	if _, within, err := fsio.ResolveWithinRoots(virtualEscape, rawRoots, canonRoots); err != nil || within {
		t.Fatalf("ResolveWithinRoots(missing/../../outside) = (within=%v, err=%v), want (false, nil)", within, err)
	}

	// 3. Exact MaxSymlinkHops (40) succeeds; MaxSymlinkHops+1 (41) fails with IsSymlinkLoop.
	chainDir := filepath.Join(allowed, "chain")
	if err := os.MkdirAll(chainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chainTarget := filepath.Join(chainDir, "leaf.txt")
	if err := os.WriteFile(chainTarget, []byte("leaf"), 0o644); err != nil {
		t.Fatal(err)
	}
	prev := "leaf.txt"
	for i := 1; i <= fsio.MaxSymlinkHops+1; i++ {
		name := "hop-" + strconv.Itoa(i)
		if err := os.Symlink(prev, filepath.Join(chainDir, name)); err != nil {
			t.Fatal(err)
		}
		prev = name
	}
	got40, within, err := fsio.ResolveWithinRoots(filepath.Join(chainDir, "hop-"+strconv.Itoa(fsio.MaxSymlinkHops)), rawRoots, canonRoots)
	if err != nil || !within || got40 != filepath.Join(canonAllowed, "chain", "leaf.txt") {
		t.Fatalf("ResolveWithinRoots(40-hop chain) = (%q, %v, %v), want leaf.txt", got40, within, err)
	}
	_, within, err = fsio.ResolveWithinRoots(filepath.Join(chainDir, "hop-"+strconv.Itoa(fsio.MaxSymlinkHops+1)), rawRoots, canonRoots)
	if within || !fsio.IsSymlinkLoop(err) {
		t.Fatalf("ResolveWithinRoots(41-hop chain) = (within=%v, err=%v), want IsSymlinkLoop", within, err)
	}

	// 4. CanonicalizeBestEffort resolves symlinked ancestor while preserving missing suffix.
	aliasRoot := filepath.Join(base, "alias-root")
	if err := os.Symlink(allowed, aliasRoot); err != nil {
		t.Fatal(err)
	}
	gotCanon := fsio.CanonicalizeBestEffort(filepath.Join(aliasRoot, "no-such-dir", "leaf"))
	wantCanon := filepath.Join(canonAllowed, "no-such-dir", "leaf")
	if gotCanon != wantCanon {
		t.Fatalf("CanonicalizeBestEffort = %q, want %q", gotCanon, wantCanon)
	}

	// 5. Uncleaned '//' and '/./' inside the root prefix are accepted without pre-cleaning
	//    away symlink-adjacent '..', and deeper roots win over shallower roots inflated with trailing slashes.
	sep := string(filepath.Separator)
	uncleanedRootPrefix := allowed + sep + sep + "." + sep + "sub" + sep + "real.txt"
	gotUncleaned, within, err := fsio.ResolveWithinRoots(uncleanedRootPrefix, rawRoots, canonRoots)
	if err != nil || !within || gotUncleaned != filepath.Join(canonAllowed, "sub", "real.txt") {
		t.Fatalf("ResolveWithinRoots(uncleaned root prefix) = (%q, %v, %v)", gotUncleaned, within, err)
	}
	inflatedShallow := base + sep + sep + sep + sep + sep + sep + sep + sep + sep + sep
	canonBase := fsio.CanonicalizeBestEffort(base)
	gotDeepPref, within, err := fsio.ResolveWithinRoots(
		filepath.Join(aliasRoot, "sub", "real.txt"),
		[]string{inflatedShallow, aliasRoot},
		[]string{canonBase, canonAllowed},
	)
	if err != nil || !within || gotDeepPref != filepath.Join(canonAllowed, "sub", "real.txt") {
		t.Fatalf("ResolveWithinRoots(deeper root vs trailing-slash shallow root) = (%q, %v, %v)", gotDeepPref, within, err)
	}

	// 6. Relative "." root accepts relative descendants and rejects "../outside".
	if _, within, err := fsio.ResolveWithinRoots(filepath.Join("sub", "leaf"), []string{"."}, []string{"."}); err != nil || !within {
		t.Fatalf("ResolveWithinRoots(rel under '.') = (within=%v, err=%v), want (true, nil)", within, err)
	}
	if _, within, err := fsio.ResolveWithinRoots(filepath.Join("..", "outside"), []string{"."}, []string{"."}); err != nil || within {
		t.Fatalf("ResolveWithinRoots('../outside' under '.') = (within=%v, err=%v), want (false, nil)", within, err)
	}
}

func TestResolveAncestorSymlinksPoliciesAndCancellation(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-boundary-confinement")
	t.Parallel()

	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonReal := fsio.CanonicalizeBestEffort(realDir)
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	resolver := fsio.OSSymlinkResolver()
	missingLeaf := filepath.Join(linkDir, "absent")
	missingDeep := filepath.Join(linkDir, "absent-parent", "absent-leaf")

	if _, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), missingLeaf, fsio.MissingDisallowed, resolver); err != nil || ok {
		t.Fatalf("MissingDisallowed on missing leaf = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	gotLeaf, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), missingLeaf, fsio.MissingLeafAllowed, resolver)
	if err != nil || !ok || gotLeaf != filepath.Join(canonReal, "absent") {
		t.Fatalf("MissingLeafAllowed on missing leaf = (%q, %v, %v)", gotLeaf, ok, err)
	}
	if _, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), missingDeep, fsio.MissingLeafAllowed, resolver); err != nil || ok {
		t.Fatalf("MissingLeafAllowed on missing parent = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// Uncleaned ".." after a symlink expands the symlink before walking "..".
	if err := os.MkdirAll(filepath.Join(realDir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "a", "target.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	deepLink := filepath.Join(base, "deep-link")
	if err := os.Symlink(filepath.Join(realDir, "a", "b"), deepLink); err != nil {
		t.Fatal(err)
	}
	rawThroughLink := deepLink + string(filepath.Separator) + ".." + string(filepath.Separator) + "target.txt"
	gotThrough, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), rawThroughLink, fsio.MissingDisallowed, resolver)
	if err != nil || !ok || gotThrough != filepath.Join(canonReal, "a", "target.txt") {
		t.Fatalf("ResolveAncestorSymlinks(deep-link/../target.txt) = (%q, %v, %v)", gotThrough, ok, err)
	}

	// OSSymlinkResolver enforces exact MaxSymlinkHops (40 succeeds, 41 fails even when target exists).
	// Anchor hopDir under canonReal so OS temp-dir symlinks (e.g. /var -> /private/var)
	// do not consume one of the 40 test hops.
	hopDir := filepath.Join(canonReal, "hops")
	if err := os.MkdirAll(hopDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hopLeaf := filepath.Join(hopDir, "final.txt")
	if err := os.WriteFile(hopLeaf, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	prevHop := "final.txt"
	for i := 1; i <= fsio.MaxSymlinkHops+1; i++ {
		name := "h-" + strconv.Itoa(i)
		if err := os.Symlink(prevHop, filepath.Join(hopDir, name)); err != nil {
			t.Fatal(err)
		}
		prevHop = name
	}
	got40, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), filepath.Join(hopDir, "h-"+strconv.Itoa(fsio.MaxSymlinkHops)), fsio.MissingDisallowed, resolver)
	if err != nil || !ok || got40 != filepath.Join(canonReal, "hops", "final.txt") {
		t.Fatalf("ResolveAncestorSymlinks(40-hop) = (%q, %v, %v), want final.txt", got40, ok, err)
	}
	if _, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), filepath.Join(hopDir, "h-"+strconv.Itoa(fsio.MaxSymlinkHops+1)), fsio.MissingDisallowed, resolver); err != nil || ok {
		t.Fatalf("ResolveAncestorSymlinks(41-hop) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := fsio.ResolveAncestorSymlinks(cancelCtx, missingLeaf, fsio.MissingLeafAllowed, fsio.SymlinkResolver{
		Lstat: func(ctx context.Context, _ string) (fs.FileInfo, error) { return nil, ctx.Err() },
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled propagation, got %v", err)
	}

	// Empty Readlink target ("") must never silently resolve as "." (parent directory).
	emptyReadlink := fsio.SymlinkResolver{
		Lstat:    resolver.Lstat,
		Readlink: func(context.Context, string) (string, error) { return "", nil },
	}
	if _, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), filepath.Join(linkDir, "child"), fsio.MissingDisallowed, emptyReadlink); err != nil || ok {
		t.Fatalf("ResolveAncestorSymlinks(empty Readlink, MissingDisallowed) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if _, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), filepath.Join(linkDir, "child"), fsio.MissingLeafAllowed, emptyReadlink); err != nil || ok {
		t.Fatalf("ResolveAncestorSymlinks(empty Readlink, MissingLeafAllowed) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}

func TestIsPathWithinRootRapidProperties(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-boundary-confinement")
	t.Parallel()

	segGen := rapid.SampledFrom([]string{"a", "ab", "abc", "repo", "repo2", "refs"})
	rapid.Check(t, func(rt *rapid.T) {
		sep := string(filepath.Separator)
		rootSegs := rapid.SliceOfN(segGen, 0, 3).Draw(rt, "rootSegs")
		candSegs := rapid.SliceOfN(segGen, 0, 5).Draw(rt, "candSegs")

		root := sep
		for _, s := range rootSegs {
			root = filepath.Join(root, s)
		}
		cand := sep
		for _, s := range candSegs {
			cand = filepath.Join(cand, s)
		}

		isPrefix := len(candSegs) >= len(rootSegs)
		if isPrefix {
			for i := range rootSegs {
				if candSegs[i] != rootSegs[i] {
					isPrefix = false
					break
				}
			}
		}
		strictPrefix := isPrefix && len(candSegs) > len(rootSegs)

		if got := fsio.IsPathWithinRoot(cand, root); got != isPrefix {
			rt.Fatalf("IsPathWithinRoot(%q, %q) = %v, want %v", cand, root, got, isPrefix)
		}
		if got := fsio.IsStrictDescendant(cand, root); got != strictPrefix {
			rt.Fatalf("IsStrictDescendant(%q, %q) = %v, want %v", cand, root, got, strictPrefix)
		}
	})
}

func TestResolveAncestorSymlinksWithEvalSymlinksHopBoundsAndMissingTail(t *testing.T) {
	stipulate.Covers(t, "REQ-filesystem-boundary-confinement")
	t.Parallel()

	base := t.TempDir()
	canonBase := fsio.CanonicalizeBestEffort(base)
	allowed := filepath.Join(canonBase, "allowed")
	outside := filepath.Join(canonBase, "outside")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Even when EvalSymlinks is populated alongside Lstat+Readlink,
	//    MaxSymlinkHops = 40 succeeds and 41 hops fails.
	fullResolver := fsio.SymlinkResolver{
		Lstat:        fsio.OSSymlinkResolver().Lstat,
		Readlink:     fsio.OSSymlinkResolver().Readlink,
		EvalSymlinks: func(_ context.Context, p string) (string, error) { return filepath.EvalSymlinks(p) },
	}
	leafTarget := filepath.Join(allowed, "leaf.txt")
	if err := os.WriteFile(leafTarget, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	cur := leafTarget
	var hop40, hop41 string
	for i := 1; i <= fsio.MaxSymlinkHops+1; i++ {
		link := filepath.Join(allowed, filepath.FromSlash("hop_"+string(rune('A'+i/26))+string(rune('a'+i%26))))
		if err := os.Symlink(cur, link); err != nil {
			t.Fatal(err)
		}
		cur = link
		if i == fsio.MaxSymlinkHops {
			hop40 = link
		}
		if i == fsio.MaxSymlinkHops+1 {
			hop41 = link
		}
	}
	if got, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), hop40, fsio.MissingDisallowed, fullResolver); err != nil || !ok || got != leafTarget {
		t.Fatalf("40-hop with EvalSymlinks = (%q, %v, %v), want (%q, true, nil)", got, ok, err, leafTarget)
	}
	if _, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), hop41, fsio.MissingDisallowed, fullResolver); err != nil || ok {
		t.Fatalf("41-hop with EvalSymlinks = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// 2. EvalSymlinks-only resolver with MissingLeafAllowed / MissingAnySuffix resolves symlinked ancestors and rejects regular-file parents.
	escParent := filepath.Join(allowed, "sym-outside")
	if err := os.Symlink(outside, escParent); err != nil {
		t.Fatal(err)
	}
	evalOnly := fsio.SymlinkResolver{
		EvalSymlinks: func(_ context.Context, p string) (string, error) { return filepath.EvalSymlinks(p) },
	}
	gotLeaf, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), filepath.Join(escParent, "missing.txt"), fsio.MissingLeafAllowed, evalOnly)
	if err != nil || !ok || fsio.IsPathWithinRoot(gotLeaf, allowed) || gotLeaf != filepath.Join(outside, "missing.txt") {
		t.Fatalf("EvalSymlinks-only MissingLeafAllowed = (%q, %v, %v), want (%q, true, nil)", gotLeaf, ok, err, filepath.Join(outside, "missing.txt"))
	}
	gotTail, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), filepath.Join(escParent, "a", "b", "c"), fsio.MissingAnySuffix, evalOnly)
	if err != nil || !ok || fsio.IsPathWithinRoot(gotTail, allowed) || gotTail != filepath.Join(outside, "a", "b", "c") {
		t.Fatalf("EvalSymlinks-only MissingAnySuffix = (%q, %v, %v), want (%q, true, nil)", gotTail, ok, err, filepath.Join(outside, "a", "b", "c"))
	}
	regDotDot := leafTarget + string(filepath.Separator) + ".." + string(filepath.Separator) + "leaf.txt"
	if _, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), regDotDot, fsio.MissingDisallowed, evalOnly); err != nil || ok {
		t.Fatalf("EvalSymlinks-only regfile/.. = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if _, ok, err := fsio.ResolveAncestorSymlinks(context.Background(), filepath.Join(leafTarget, "missing.txt"), fsio.MissingLeafAllowed, evalOnly); err != nil || ok {
		t.Fatalf("EvalSymlinks-only regfile/missing = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// 3. CanonicalizeBestEffort resolves symlinked ancestors across multi-segment missing tails.
	if got := fsio.CanonicalizeBestEffort(filepath.Join(escParent, "nested1", "nested2", "repo.git")); got != filepath.Join(outside, "nested1", "nested2", "repo.git") {
		t.Fatalf("CanonicalizeBestEffort multi-segment missing tail = %q, want %q", got, filepath.Join(outside, "nested1", "nested2", "repo.git"))
	}
}
