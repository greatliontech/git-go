package reffiles_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
	"pgregory.net/rapid"
)

type lockWaitProbeContext struct {
	context.Context
	doneCalls atomic.Int64
	once      sync.Once
	onWait    func()
}

func (c *lockWaitProbeContext) Done() <-chan struct{} {
	c.doneCalls.Add(1)
	if c.onWait != nil {
		c.once.Do(c.onWait)
	}
	return c.Context.Done()
}

func TestOpenPropertiesLookupEachAndSymlinks(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()

	// REQ-reference-files-open-cancel: already-cancelled context fails before inspecting storage.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	missingDir := filepath.Join(root, "does-not-exist")
	if _, err := reffiles.Open(cancelledCtx, missingDir, object.SHA1, reffiles.Options{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(cancelled) = %v, want context.Canceled before stat", err)
	}
	if _, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{LooseLockTimeout: -time.Millisecond}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Open(negative loose timeout) = %v, want ErrStorageFailure", err)
	}
	if _, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{PackedLockTimeout: -time.Millisecond}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Open(negative packed timeout) = %v, want ErrStorageFailure", err)
	}
	if _, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{CoordinationLockTimeout: -time.Millisecond}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Open(negative coord timeout) = %v, want ErrStorageFailure", err)
	}
	if _, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{CaseSensitivity: reffiles.CaseSensitivity(99)}); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Open(invalid CaseSensitivity) = %v, want ErrStorageFailure", err)
	}

	// REQ-reference-files-open-live, REQ-reference-files-open-success: succeeds with absent packed-refs and absent logs/ without creating files.
	repoRoot := filepath.Join(root, "repo")
	if err := os.MkdirAll(repoRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	opts := reffiles.DefaultOptions()
	opts.AccessBoundary = repoRoot
	opts.RepoDir = repoRoot
	opts.Validator = testDefaultValidator{}
	opts.MemberFilter = testIsGitDirMember
	opts.SymlinkTargetMatcher = testIsSymlinkRefTarget
	s, err := reffiles.Open(ctx, repoRoot, object.SHA1, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	entries, err := os.ReadDir(repoRoot)
	if err != nil || len(entries) != 0 {
		t.Fatalf("Open created files in empty root: entries=%v err=%v", entries, err)
	}

	props := s.Properties()
	logProps := s.ReflogProperties()
	if props.AtomicScope != reference.AtomicPerRef ||
		props.ScanSnapshot ||
		logProps.Retention != reflog.RetentionDeletedOnRefDelete ||
		len(props.RefusedTransitions) != 0 ||
		logProps.MaxEntryBytes != reflog.MaxHistoryEntryBytes {
		t.Fatalf("unexpected Properties: %+v logProps: %+v", props, logProps)
	}

	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	c3 := oid(t, object.SHA1, '3')
	peeledID := oid(t, object.SHA1, '4')

	// Seed packed-refs, loose files, symlinks, and non-member root files (REQ-reference-files-other-root-files).
	packedBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
		{Name: reference.MustNewName("refs/heads/main"), ID: c1},
		{Name: reference.MustNewName("refs/heads/packed-only"), ID: c2},
		{Name: reference.MustNewName("refs/tags/v1"), ID: c3, PeeledID: peeledID},
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "packed-refs"), packedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, nonMember := range []string{"FETCH_HEAD", "MERGE_HEAD", "config", "packed-refs.lock", "FOO"} {
		if err := os.WriteFile(filepath.Join(repoRoot, nonMember), []byte("not a ref\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, "refs", "heads", ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "refs", "heads", ".hidden", "ignored"), []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "refs", "heads", "main.lock"), []byte("lock"), 0o644); err != nil {
		t.Fatal(err)
	}

	// REQ-reference-files-fresh: external replacement of packed-refs is observed immediately on next Lookup.
	vPacked, err := s.Lookup(ctx, reference.MustNewName("refs/heads/packed-only"))
	if err != nil || vPacked.TargetID() != c2 {
		t.Fatalf("Lookup(packed-only) = (%v, %v), want %s", vPacked, err, c2)
	}

	// REQ-reference-files-loose-first: loose shadows packed.
	if err := os.WriteFile(filepath.Join(repoRoot, "refs", "heads", "main"), []byte(strings.ToUpper(c2.String())+" trailing note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vMain, err := s.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || vMain.TargetID() != c2 {
		t.Fatalf("Lookup(main loose over packed) = (%v, %v), want %s", vMain, err, c2)
	}

	// REQ-reference-files-broken-shadow: broken loose value shadows valid packed value rather than falling back!
	if err := os.WriteFile(filepath.Join(repoRoot, "refs", "heads", "main"), []byte("corrupt-loose-bytes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(ctx, reference.MustNewName("refs/heads/main")); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("Lookup(broken loose shadowing packed) = %v, want ErrCorrupt", err)
	}

	// REQ-reference-files-symbolic-symlink: symlink whose link text begins "refs/" and is a valid ref name -> Symbolic.
	if err := os.Symlink("refs/heads/packed-only", filepath.Join(repoRoot, "HEAD")); err != nil {
		t.Fatal(err)
	}
	vHead, err := s.Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || !vHead.IsSymbolic() || vHead.Target().String() != "refs/heads/packed-only" {
		t.Fatalf("Lookup(HEAD symlink refs/...) = (%v, %v)", vHead, err)
	}

	// REQ-reference-files-other-symlink + AccessBoundary: relative symlink inside repoRoot reads target file;
	// symlink escaping AccessBoundary fails with ErrStorageFailure.
	targetPayload := filepath.Join(repoRoot, "target-id-file")
	if err := os.WriteFile(targetPayload, []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../target-id-file", filepath.Join(repoRoot, "refs", "heads", "rel-sym")); err != nil {
		t.Fatal(err)
	}
	vRel, err := s.Lookup(ctx, reference.MustNewName("refs/heads/rel-sym"))
	if err != nil || !vRel.IsDirect() || vRel.TargetID() != c1 {
		t.Fatalf("Lookup(rel-sym) = (%v, %v), want Direct(%s)", vRel, err, c1)
	}

	outsideFile := filepath.Join(root, "outside-secret")
	if err := os.WriteFile(outsideFile, []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(repoRoot, "refs", "heads", "escape-sym")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(ctx, reference.MustNewName("refs/heads/escape-sym")); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Lookup(escape-sym outside AccessBoundary) = %v, want ErrStorageFailure", err)
	}
	_ = os.Remove(filepath.Join(repoRoot, "refs", "heads", "escape-sym"))

	// Verify Scanner.Each merges loose and packed, shadows main as Broken, yields peeled tag,
	// and omits FETCH_HEAD, MERGE_HEAD, FOO, .hidden/*, and *.lock (REQ-reference-files-membership, REQ-reference-files-other-root-files).
	var gotNames []string
	var mainBroken bool
	var gotPeeled object.ID
	if err := s.Each(ctx, "", func(r reference.Ref) error {
		gotNames = append(gotNames, r.Name)
		if r.Name == "refs/heads/main" {
			mainBroken = r.Broken
		}
		if r.Name == "refs/tags/v1" {
			gotPeeled, _ = r.Value.PeeledID()
		}
		return nil
	}); err != nil {
		t.Fatalf("Each: %v", err)
	}
	wantNames := []string{
		"HEAD",
		"refs/heads/main",
		"refs/heads/packed-only",
		"refs/heads/rel-sym",
		"refs/tags/v1",
	}
	if !slices.Equal(gotNames, wantNames) || !mainBroken || gotPeeled != peeledID {
		t.Fatalf("Each = %v (mainBroken=%v, gotPeeled=%s), want %v", gotNames, mainBroken, gotPeeled, wantNames)
	}
}

func TestBrokenFenceDoesNotLeakLockfileSentinels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	owner := reference.NewStoreID()
	s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{CoordinationOwner: owner})
	if err != nil {
		t.Fatal(err)
	}
	main := reference.MustNewName("refs/heads/main")
	c1 := oid(t, object.SHA1, '1')
	hold := &fenceSwapHold{
		owner:    owner,
		lockPath: filepath.Join(root, "logs", "refs", "heads", "main.lock"),
	}
	holdCtx := reference.WithCoordinationHold(ctx, hold)

	if _, err := s.UpdateWithLog(holdCtx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: main,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "seed"}),
		}},
	}); err != nil {
		t.Fatal(err)
	}

	_, expErr := s.Expire(holdCtx, reffiles.ExpireOptions{Name: main, CutoffSeconds: 100})
	if !errors.Is(expErr, reference.ErrStorageFailure) {
		t.Fatalf("Expire on broken fence = %v, want reference.ErrStorageFailure", expErr)
	}
	if errors.Is(expErr, lockfile.ErrBrokenFence) || errors.Is(expErr, lockfile.ErrStorageFailure) {
		t.Fatalf("Expire leaked lockfile sentinel: %v", expErr)
	}
}

func TestRawStoreAndStructuralIgnorePath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	peerRoot := t.TempDir()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')

	// Seed structural neighbor directory ("reftable/nested/table") and file ("FETCH_HEAD"),
	// policy-filtered paths ("FOO", "custom/branch"), and excluded name ("refs/bisect/bad").
	if err := os.MkdirAll(filepath.Join(root, "reftable", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "reftable", "nested", "0x0001.ref"), []byte("not-a-ref\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "logs", "reftable", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "logs", "reftable", "nested", "0x0001.ref"), []byte("not-a-log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "FETCH_HEAD"), []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "FOO"), []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "custom"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "custom", "branch"), []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "refs", "bisect"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "refs", "bisect", "bad"), []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "refs", "heads", "main"), []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var visitedIgnore []string
	ignoreFn := func(relPath string, isDir bool) bool {
		visitedIgnore = append(visitedIgnore, relPath)
		if isDir {
			return relPath == "reftable"
		}
		return relPath == "FETCH_HEAD"
	}

	bisectRef := reference.MustNewName("refs/bisect/bad")
	mainRef := reference.MustNewName("refs/heads/main")
	fooRef := reference.MustNewName("FOO")
	customRef := reference.MustNewName("custom/branch")
	headRef := reference.MustNewName("HEAD")

	s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
		EnablePackedRefs: true,
		IgnorePath:       ignoreFn,
		MemberFilter:     testIsGitDirMember,
		Validator:        testDefaultValidator{},
		ExcludeNames:     func(n reference.Name) bool { return n == bisectRef },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	peerStore, err := reffiles.Open(ctx, peerRoot, object.SHA1, reffiles.Options{
		EnablePackedRefs: true,
		IgnorePath:       ignoreFn,
		MemberFilter:     testIsGitDirMember,
		Validator:        testDefaultValidator{},
	})
	if err != nil {
		t.Fatalf("Open peer: %v", err)
	}

	// 1. Policy view omits FOO, custom/branch, refs/bisect/bad, FETCH_HEAD, and prunes reftable/ in O(1).
	visitedIgnore = nil
	var viewNames []string
	if err := s.Each(ctx, "", func(r reference.Ref) error {
		viewNames = append(viewNames, r.Name)
		return nil
	}); err != nil {
		t.Fatalf("s.Each: %v", err)
	}
	if !slices.Equal(viewNames, []string{"refs/heads/main"}) {
		t.Fatalf("s.Each = %v, want [refs/heads/main]", viewNames)
	}
	if slices.Contains(visitedIgnore, "reftable/nested") || slices.Contains(visitedIgnore, "reftable/nested/0x0001.ref") {
		t.Fatalf("IgnorePath failed to prune reftable/ in O(1) during Each; visited %v", visitedIgnore)
	}
	visitedIgnore = nil
	if _, err := s.HistoryNames(ctx); err != nil {
		t.Fatalf("s.HistoryNames: %v", err)
	}
	if slices.Contains(visitedIgnore, "reftable/nested") || slices.Contains(visitedIgnore, "reftable/nested/0x0001.ref") {
		t.Fatalf("IgnorePath failed to prune logs/reftable/ in O(1) during HistoryNames; visited %v", visitedIgnore)
	}

	// 2. BindValidator, WithExcludeNames, and BindPeerPair preserve per-view MemberFilter.
	natView := s.BindValidator(nil).WithExcludeNames(nil)
	pairedSelf, _ := reffiles.BindPeerPair(natView, peerStore)
	for label, v := range map[string]*reffiles.Store{
		"BindValidator+WithExcludeNames": natView,
		"BindPeerPair":                   pairedSelf,
	} {
		if _, lErr := v.Lookup(ctx, customRef); !errors.Is(lErr, reference.ErrInvalidName) {
			t.Fatalf("%s: Lookup(custom/branch) = %v, want ErrInvalidName from preserved MemberFilter", label, lErr)
		}
	}

	// Even when NativeUpdateRefConfig (AdmitsNonMemberOperands) is bound, structural IgnorePath
	// still rejects Lookup, Update, symbolic target writes, and History operations.
	compatView := s.BindValidator(testNativeUpdateRefValidator{})
	for _, ignoredRaw := range []string{"FETCH_HEAD", "reftable/nested/0x0001.ref"} {
		igName := reference.MustNewName(ignoredRaw)
		if _, err := compatView.Lookup(ctx, igName); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("compatView.Lookup(%q) = %v, want ErrInvalidName", ignoredRaw, err)
		}
		if _, err := compatView.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: igName, NoDeref: true, New: reference.SetDirect(c2)}},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("compatView.Update(%q) = %v, want ErrInvalidName", ignoredRaw, err)
		}
		if _, err := compatView.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: headRef, NoDeref: true, New: reference.SetSymbolic(igName)}},
		}); !errors.Is(err, reference.ErrInvalidNewValue) {
			t.Fatalf("compatView.Update(HEAD -> %q) = %v, want ErrInvalidNewValue", ignoredRaw, err)
		}
		if _, err := compatView.History(ctx, igName); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("compatView.History(%q) = %v, want ErrInvalidName", ignoredRaw, err)
		}
		if _, err := compatView.HasHistory(ctx, igName); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("compatView.HasHistory(%q) = %v, want ErrInvalidName", ignoredRaw, err)
		}
		if err := compatView.AppendHistory(ctx, reflog.AppendRequest{
			Name: igName, NewID: c2, Committer: testIdent(1), Message: "ig",
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("compatView.AppendHistory(%q) = %v, want ErrInvalidName", ignoredRaw, err)
		}
	}

	// 3. RawStore (via RawViewProvider) clears Validator, ExcludeNames, and MemberFilter
	// while keeping structural IgnorePath active!
	rvp, ok := reference.UnwrapAs[reference.RawViewProvider](pairedSelf)
	if !ok {
		t.Fatalf("expected *Store to satisfy reference.RawViewProvider")
	}
	rawStore := rvp.RawStore()
	if vr, ok := reference.UnwrapAs[reference.ValidatorReporter](rawStore); !ok || vr.Validator() != nil {
		t.Fatalf("RawStore Validator = %v (ok=%v), want nil", vr, ok)
	}

	visitedIgnore = nil
	var rawNames []string
	if err := rawStore.Each(ctx, "", func(r reference.Ref) error {
		rawNames = append(rawNames, r.Name)
		return nil
	}); err != nil {
		t.Fatalf("rawStore.Each: %v", err)
	}
	wantRaw := []string{"FOO", "custom/branch", "refs/bisect/bad", "refs/heads/main"}
	if !slices.Equal(rawNames, wantRaw) {
		t.Fatalf("rawStore.Each = %v, want %v", rawNames, wantRaw)
	}
	if slices.Contains(visitedIgnore, "reftable/nested") {
		t.Fatalf("rawStore.Each failed to preserve IgnorePath O(1) pruning; visited %v", visitedIgnore)
	}
	for _, admittedByRaw := range []reference.Name{fooRef, customRef, bisectRef, mainRef} {
		if v, err := rawStore.Lookup(ctx, admittedByRaw); err != nil || v.TargetID() != c1 {
			t.Fatalf("rawStore.Lookup(%s) = (%v, %v), want %s", admittedByRaw, v, err, c1)
		}
	}
	if _, err := rawStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: customRef, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)}},
	}); err != nil {
		t.Fatalf("rawStore.Update(custom/branch): %v", err)
	}
	for _, stillIgnored := range []string{"FETCH_HEAD", "reftable/nested/0x0001.ref"} {
		igName := reference.MustNewName(stillIgnored)
		if _, err := rawStore.Lookup(ctx, igName); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("rawStore.Lookup(%q) = %v, want ErrInvalidName (IgnorePath stays active)", stillIgnored, err)
		}
		if _, err := rawStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: igName, New: reference.SetDirect(c2)}},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("rawStore.Update(%q) = %v, want ErrInvalidName (IgnorePath stays active)", stillIgnored, err)
		}
	}
}

func TestAccessBoundaryFilesystemRootAllowsResolvedSymlink(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	fsRoot := filepath.VolumeName(tmp) + string(filepath.Separator)

	repoDir := filepath.Join(tmp, "repo")
	extDir := filepath.Join(tmp, "ext")
	if err := os.MkdirAll(filepath.Join(repoDir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}

	c1 := oid(t, object.SHA1, 'a')
	targetFile := filepath.Join(extDir, "target-oid")
	if err := os.WriteFile(targetFile, []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetFile, filepath.Join(repoDir, "refs", "heads", "linked")); err != nil {
		t.Fatal(err)
	}

	s, err := reffiles.Open(ctx, repoDir, object.SHA1, reffiles.Options{
		AccessBoundary: fsRoot,
	})
	if err != nil {
		t.Fatalf("Open with AccessBoundary=%q: %v", fsRoot, err)
	}

	got, err := s.Lookup(ctx, reference.MustNewName("refs/heads/linked"))
	if err != nil {
		t.Fatalf("Lookup(refs/heads/linked) under filesystem root boundary %q: %v", fsRoot, err)
	}
	if got.TargetID() != c1 {
		t.Fatalf("Lookup TargetID = %s, want %s", got.TargetID(), c1)
	}
}

func TestLockfileStorageFailurePreservesOSCauseWithoutSentinels(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX directory 0o555 permission check is not enforced on Windows or when running as root")
	}
	t.Parallel()

	ctx := context.Background()
	repoDir := t.TempDir()
	headsDir := filepath.Join(repoDir, "refs", "heads")
	if err := os.MkdirAll(headsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(headsDir, 0o755) })

	s, err := reffiles.Open(ctx, repoDir, object.SHA1, reffiles.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(headsDir, 0o555); err != nil {
		t.Fatal(err)
	}

	c1 := oid(t, object.SHA1, 'b')
	_, err = s.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/heads/main"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(c1),
			},
		},
	})
	if !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Update on read-only directory = %v, want reference.ErrStorageFailure", err)
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Update error %v lost os.ErrPermission cause", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("Update error %v lost *os.PathError chain", err)
	}
	for _, sentinel := range []error{
		lockfile.ErrStorageFailure,
		lockfile.ErrLockHeld,
		lockfile.ErrOutcomeUnknown,
		lockfile.ErrBrokenFence,
	} {
		if errors.Is(err, sentinel) {
			t.Fatalf("Update error %v leaked internal lockfile sentinel %v", err, sentinel)
		}
	}
}

func TestPlainValueOptionsZeroVsDefaultAndCaseSensitivity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	def := reffiles.DefaultOptions()
	if def.LooseLockTimeout != reffiles.DefaultLooseLockTimeout ||
		def.PackedLockTimeout != reffiles.DefaultPackedLockTimeout ||
		def.CoordinationLockTimeout != reffiles.DefaultCoordinationLockTimeout ||
		def.CaseSensitivity != reffiles.CaseSensitivityAuto ||
		!def.EnablePackedRefs {
		t.Fatalf("DefaultOptions() = %+v, unexpected defaults", def)
	}

	root := t.TempDir()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	peeled := oid(t, object.SHA1, '3')
	packedRef := reference.MustNewName("refs/heads/packed-only")
	tagRef := reference.MustNewName("refs/tags/v1")
	looseRef := reference.MustNewName("refs/heads/loose")

	packedBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
		{Name: packedRef, ID: c1},
		{Name: tagRef, ID: c2, PeeledID: peeled},
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "packed-refs"), packedBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Zero Options{}: EnablePackedRefs is false, lock timeouts are 0, CaseSensitivity is CaseSensitivityAuto.
	zeroStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{})
	if err != nil {
		t.Fatalf("Open(Options{}): %v", err)
	}
	if _, err := zeroStore.Lookup(ctx, packedRef); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("zero Options Lookup(packedRef) = %v, want ErrNotExist", err)
	}
	if _, err := zeroStore.PackRefs(ctx, reffiles.PackOptions{}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("zero Options PackRefs = %v, want ErrCapabilityUnavailable", err)
	}
	if err := reference.Apply(ctx, zeroStore, reference.Update{Name: looseRef, New: reference.SetDirect(c1)}); err != nil {
		t.Fatalf("zero Options Apply(looseRef): %v", err)
	}
	var zeroScanned []string
	if err := zeroStore.EachPeeled(ctx, "", func(r reference.Ref) error {
		zeroScanned = append(zeroScanned, r.Name)
		return nil
	}); err != nil {
		t.Fatalf("zero Options EachPeeled: %v", err)
	}
	if !slices.Equal(zeroScanned, []string{looseRef.String()}) {
		t.Fatalf("zero Options EachPeeled = %v, want [%s]", zeroScanned, looseRef)
	}

	// Zero lock timeout fails immediately without entering retry backoff when loose lock is held.
	lockPath := filepath.Join(root, "refs", "heads", "loose.lock")
	if err := os.WriteFile(lockPath, []byte("held"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(lockPath) })
	zeroProbeCtx := &lockWaitProbeContext{
		Context: ctx,
		onWait:  func() { _ = os.Remove(lockPath) },
	}
	if err := reference.Apply(zeroProbeCtx, zeroStore, reference.Update{Name: looseRef, New: reference.SetDirect(c2)}); !errors.Is(err, reference.ErrLockHeld) {
		t.Fatalf("zero Options Apply under held lock = %v, want ErrLockHeld", err)
	}
	if calls := zeroProbeCtx.doneCalls.Load(); calls != 0 {
		t.Fatalf("zero Options entered lock-wait backoff %d times, want 0", calls)
	}

	// Self-verify the backoff probe: a positive LooseLockTimeout enters WaitBackoff,
	// releases lockPath via onWait on the first backoff step, and succeeds.
	waitStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
		LooseLockTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Open(positive LooseLockTimeout): %v", err)
	}
	waitProbeCtx := &lockWaitProbeContext{
		Context: ctx,
		onWait:  func() { _ = os.Remove(lockPath) },
	}
	if err := reference.Apply(waitProbeCtx, waitStore, reference.Update{Name: looseRef, New: reference.SetDirect(c2)}); err != nil {
		t.Fatalf("positive LooseLockTimeout Apply after lock release: %v", err)
	}
	if waitProbeCtx.doneCalls.Load() == 0 {
		t.Fatalf("positive LooseLockTimeout did not enter WaitBackoff")
	}

	defOpts := reffiles.DefaultOptions()
	if defOpts.LooseLockTimeout != reffiles.DefaultLooseLockTimeout ||
		defOpts.PackedLockTimeout != reffiles.DefaultPackedLockTimeout ||
		defOpts.CoordinationLockTimeout != reffiles.DefaultCoordinationLockTimeout ||
		!defOpts.EnablePackedRefs {
		t.Fatalf("DefaultOptions() = %+v, want default timeouts and EnablePackedRefs=true", defOpts)
	}

	// Explicit CaseSensitive vs CaseInsensitive overrides.
	csStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
		CaseSensitivity: reffiles.CaseSensitive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if csStore.Properties().CaseConflictsPossible {
		t.Fatalf("CaseSensitive Properties().CaseConflictsPossible = true, want false")
	}
	ciStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
		CaseSensitivity: reffiles.CaseInsensitive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ciStore.Properties().CaseConflictsPossible {
		t.Fatalf("CaseInsensitive Properties().CaseConflictsPossible = false, want true")
	}
	if _, err := ciStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/CaseBranch"), New: reference.SetDirect(c1)},
			{Name: reference.MustNewName("refs/heads/casebranch"), New: reference.SetDirect(c2)},
		},
	}); !errors.Is(err, reference.ErrCaseConflict) {
		t.Fatalf("CaseInsensitive batch case collision = %v, want ErrCaseConflict", err)
	}
	// Case-rename batch (delete lowercase + create uppercase in same batch) must
	// defer the creation lock on case-insensitive stores so APFS/NTFS do not
	// self-deadlock with ErrLockHeld. Verify DeferredLock and on-disk lock state
	// in PhasePrepared so this invariant is enforced even on case-sensitive Linux.
	if _, err := ciStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/casebranch"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatalf("seed refs/heads/casebranch: %v", err)
	}
	var createDeferred, deleteDeferred bool
	var preparedLocks []string
	if _, err := ciStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/CaseBranch"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)},
			{Name: reference.MustNewName("refs/heads/casebranch"), Old: reference.ExpectID(c1), New: reference.Delete()},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				createDeferred = ev.Updates[0].DeferredLock
				deleteDeferred = ev.Updates[1].DeferredLock
				if ents, rErr := os.ReadDir(filepath.Join(root, "refs", "heads")); rErr == nil {
					for _, ent := range ents {
						if strings.HasSuffix(ent.Name(), ".lock") {
							preparedLocks = append(preparedLocks, ent.Name())
						}
					}
				}
			}
			return nil
		}),
	}); err != nil {
		t.Fatalf("CaseInsensitive case-rename batch failed: %v", err)
	}
	if !createDeferred || deleteDeferred {
		t.Fatalf("PhasePrepared deferred = (create=%v, delete=%v), want (true, false)", createDeferred, deleteDeferred)
	}
	if !slices.Equal(preparedLocks, []string{"casebranch.lock"}) {
		t.Fatalf("PhasePrepared held locks = %v, want [casebranch.lock] only", preparedLocks)
	}
	if _, err := os.Stat(filepath.Join(root, "refs", "heads", "CaseBranch")); err != nil {
		t.Fatalf("expected CaseBranch loose ref: %v", err)
	}
	// Check exact casing via Each (Lookup alone folds on APFS/NTFS).
	var seenNames []string
	if err := ciStore.Each(ctx, "refs/heads/", func(ent reference.Ref) error {
		if strings.EqualFold(ent.Name, "refs/heads/casebranch") {
			seenNames = append(seenNames, ent.Name)
		}
		return nil
	}); err != nil {
		t.Fatalf("Each after case-rename: %v", err)
	}
	if len(seenNames) != 1 || seenNames[0] != "refs/heads/CaseBranch" {
		t.Fatalf("Each after case-rename = %v, want [refs/heads/CaseBranch]", seenNames)
	}
	// Verify reverse case-rename (delete uppercase + create lowercase) and Partial colliding batch.
	var revCreateDeferred, revDeleteDeferred bool
	if _, err := ciStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/CaseBranch"), Old: reference.ExpectID(c2), New: reference.Delete()},
			{Name: reference.MustNewName("refs/heads/casebranch"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				revDeleteDeferred = ev.Updates[0].DeferredLock
				revCreateDeferred = ev.Updates[1].DeferredLock
			}
			return nil
		}),
	}); err != nil {
		t.Fatalf("CaseInsensitive reverse case-rename failed: %v", err)
	}
	if !revCreateDeferred || revDeleteDeferred {
		t.Fatalf("reverse PhasePrepared deferred = (create=%v, delete=%v), want (true, false)", revCreateDeferred, revDeleteDeferred)
	}
	var partialLocks []string
	partRes, err := ciStore.Update(ctx, reference.Batch{
		Partial: true,
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/PartCase"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
			{Name: reference.MustNewName("refs/heads/partcase"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared {
				if ents, rErr := os.ReadDir(filepath.Join(root, "refs", "heads")); rErr == nil {
					for _, ent := range ents {
						if strings.HasSuffix(ent.Name(), ".lock") {
							partialLocks = append(partialLocks, ent.Name())
						}
					}
				}
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("CaseInsensitive Partial colliding batch err = %v", err)
	}
	if !slices.Equal(partialLocks, []string{"PartCase.lock"}) || !partRes.Outcomes[0].Applied || !partRes.Outcomes[1].Rejected || !errors.Is(partRes.Outcomes[1].Err, reference.ErrCaseConflict) {
		t.Fatalf("Partial colliding outcomes = %+v (locks=%v)", partRes.Outcomes, partialLocks)
	}

	// DefaultOptions() enables packed-refs reading and packing.
	defStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatalf("Open(DefaultOptions()): %v", err)
	}
	if v, err := defStore.Lookup(ctx, packedRef); err != nil || v.TargetID() != c1 {
		t.Fatalf("DefaultOptions Lookup(packedRef) = (%v, %v), want %s", v, err, c1)
	}

	rapid.Check(t, func(rt *rapid.T) {
		enablePacked := rapid.Bool().Draw(rt, "enablePacked")
		mode := rapid.SampledFrom([]reffiles.CaseSensitivity{
			reffiles.CaseSensitivityAuto,
			reffiles.CaseSensitive,
			reffiles.CaseInsensitive,
		}).Draw(rt, "caseMode")
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "packed-refs"), packedBytes, 0o644); err != nil {
			rt.Fatal(err)
		}
		st, err := reffiles.Open(ctx, dir, object.SHA1, reffiles.Options{
			EnablePackedRefs: enablePacked,
			CaseSensitivity:  mode,
		})
		if err != nil {
			rt.Fatal(err)
		}
		if mode == reffiles.CaseSensitive && st.Properties().CaseConflictsPossible {
			rt.Fatalf("CaseSensitive reported CaseConflictsPossible=true")
		}
		if mode == reffiles.CaseInsensitive && !st.Properties().CaseConflictsPossible {
			rt.Fatalf("CaseInsensitive reported CaseConflictsPossible=false")
		}
		_, lErr := st.Lookup(ctx, packedRef)
		if enablePacked && lErr != nil {
			rt.Fatalf("EnablePackedRefs=true Lookup failed: %v", lErr)
		}
		if !enablePacked && !errors.Is(lErr, reference.ErrNotExist) {
			rt.Fatalf("EnablePackedRefs=false Lookup = %v, want ErrNotExist", lErr)
		}
	})
}
