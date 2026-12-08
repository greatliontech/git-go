package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSwapRenameCopyReverseTypeChangeAndSymlinkSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-reverse",
		"REQ-patch-apply-path-changes",
		"REQ-patch-apply-safety",
		"REQ-patch-apply-empty",
		"REQ-patch-apply-reconstruction",
		"REQ-patch-apply-precedence",
		"REQ-patch-apply-refusal",
	)

	ctx := context.Background()

	// 1. Same-input swap rename cycle: A -> B and B -> A!
	swapWire := []byte(
		"diff --git a/A.txt b/B.txt\n" +
			"similarity index 100%\n" +
			"rename from A.txt\n" +
			"rename to B.txt\n" +
			"diff --git a/B.txt b/A.txt\n" +
			"similarity index 100%\n" +
			"rename from B.txt\n" +
			"rename to A.txt\n",
	)
	bA := mustMemBlob(object.SHA1, []byte("from-A\n"))
	bB := mustMemBlob(object.SHA1, []byte("from-B\n"))
	store := newTestObjectReader(object.SHA1, bA, bB)
	baseTree, err := object.ModifyTree(ctx, object.SHA1, nil,
		object.MustNewTreeEdit("A.txt", object.ModeRegular, bA),
		object.MustNewTreeEdit("B.txt", object.ModeRegular, bB),
	)
	if err != nil {
		t.Fatalf("ModifyTree swap base: %v", err)
	}
	if err := store.Persist(ctx, baseTree); err != nil {
		t.Fatalf("Persist baseTree: %v", err)
	}

	swapRep, err := ApplyWire(ctx, TreeTargetSource(baseTree, store), store, swapWire, DefaultApplyOptions())
	if err != nil {
		t.Fatalf("ApplyWire swap rename failed: %v", err)
	}
	instRes, err := InstallTree(ctx, object.SHA1, baseTree, store, store, swapRep)
	if err != nil {
		t.Fatalf("InstallTree swap rename failed: %v", err)
	}
	entA, _ := object.LookupPath(ctx, instRes.Tree, "A.txt")
	entB, _ := object.LookupPath(ctx, instRes.Tree, "B.txt")
	if entA.TargetID() != bB.ID() || entB.TargetID() != bA.ID() {
		t.Fatalf("swap rename tree mismatch: A=%s (want %s), B=%s (want %s)", entA.TargetID(), bB.ID(), entB.TargetID(), bA.ID())
	}

	// 2. Copy + Reverse (`REQ-patch-apply-reverse` & `REQ-patch-apply-path-changes`):
	// forward creates copy destination while keeping source; reverse exchanges
	// Old <-> New (`copy from C.txt / copy to A.txt`), refusing if `A.txt` still
	// exists and copying `C.txt -> A.txt` when `A.txt` is absent!
	copyWire := []byte(
		"diff --git a/A.txt b/C.txt\n" +
			"similarity index 100%\n" +
			"copy from A.txt\n" +
			"copy to C.txt\n",
	)
	copyRep, err := ApplyWire(ctx, TreeTargetSource(baseTree, store), store, copyWire, DefaultApplyOptions())
	if err != nil {
		t.Fatalf("ApplyWire copy failed: %v", err)
	}
	copyInstalled, err := InstallTree(ctx, object.SHA1, baseTree, store, store, copyRep)
	if err != nil {
		t.Fatalf("InstallTree copy failed: %v", err)
	}
	if _, err := object.LookupPath(ctx, copyInstalled.Tree, "A.txt"); err != nil {
		t.Fatalf("copy removed source A.txt: %v", err)
	}
	if _, err := object.LookupPath(ctx, copyInstalled.Tree, "C.txt"); err != nil {
		t.Fatalf("copy did not create destination C.txt: %v", err)
	}
	revOpts := DefaultApplyOptions()
	revOpts.Reverse = true
	_, occupiedRevErr := ApplyWire(ctx, TreeTargetSource(copyInstalled.Tree, store), store, copyWire, revOpts)
	var occNA *NotApplicableError
	if !errors.As(occupiedRevErr, &occNA) || occNA.Condition != ConditionTargetExists {
		t.Fatalf("expected ConditionTargetExists reversing copy onto existing A.txt, got %v", occupiedRevErr)
	}
	withoutA, err := object.ModifyTree(ctx, object.SHA1, copyInstalled.Tree, object.TreeEdit{Path: "A.txt", Delete: true})
	if err != nil {
		t.Fatalf("ModifyTree delete A.txt: %v", err)
	}
	_ = store.Persist(ctx, withoutA)
	revCopyRep, err := ApplyWire(ctx, TreeTargetSource(withoutA, store), store, copyWire, revOpts)
	if err != nil {
		t.Fatalf("ApplyWire reverse copy failed: %v", err)
	}
	revInstalled, err := InstallTree(ctx, object.SHA1, withoutA, store, store, revCopyRep)
	if err != nil {
		t.Fatalf("InstallTree reverse copy failed: %v", err)
	}
	if revInstalled.RootID != copyInstalled.RootID {
		t.Fatalf("reverse copy tree ID = %s, want %s", revInstalled.RootID, copyInstalled.RootID)
	}

	// 3. Symlink safety:
	// - Writing `link/child.txt` when `link` is an existing symlink -> ErrUnsafePath!
	// - Removing symlink `link` and adding `link/child.txt` in the SAME patchset -> succeeds!
	// - Creating symlink `newlink` and writing `newlink/child.txt` in the SAME patchset -> ErrUnsafePath!
	symSrc := MemoryTargetSource(map[string]FileState{
		"link": {Present: true, Mode: object.ModeSymlink, Content: []byte("target")},
	})
	beyondWire := []byte(
		"diff --git a/link/child.txt b/link/child.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/link/child.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+evil\n",
	)
	if _, err := ApplyWire(ctx, symSrc, nil, beyondWire, DefaultApplyOptions()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath writing beyond existing symlink, got %v", err)
	}

	replaceSymWire := []byte(
		"diff --git a/link b/link\n" +
			"deleted file mode 120000\n" +
			"--- a/link\n" +
			"+++ /dev/null\n" +
			"@@ -1,1 +0,0 @@\n" +
			"-target\n" +
			"\\ No newline at end of file\n" +
			"diff --git a/link/child.txt b/link/child.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/link/child.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+safe\n",
	)
	if _, err := ApplyWire(ctx, symSrc, nil, replaceSymWire, DefaultApplyOptions()); err != nil {
		t.Fatalf("expected removing symlink then creating child to succeed, got %v", err)
	}

	createSymThenWrite := []byte(
		"diff --git a/newlink b/newlink\n" +
			"new file mode 120000\n" +
			"--- /dev/null\n" +
			"+++ b/newlink\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+/etc\n" +
			"\\ No newline at end of file\n" +
			"diff --git a/newlink/pwn b/newlink/pwn\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/newlink/pwn\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+bad\n",
	)
	if _, err := ApplyWire(ctx, MemoryTargetSource(nil), nil, createSymThenWrite, DefaultApplyOptions()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath when earlier patch creates parent symlink, got %v", err)
	}

	// 100%-similarity rename of target symlink (`0120000` resolved from TargetSource) + child write
	// fails with ErrUnsafePath in BOTH `[rename, create]` and `[create, rename]` section orders!
	symRenameSrc := MemoryTargetSource(map[string]FileState{
		"sym_src": {Present: true, Mode: object.ModeSymlink, Content: []byte("/outside")},
	})
	renSymThenCreate := []byte(
		"diff --git a/sym_src b/sym_dir\n" +
			"similarity index 100%\n" +
			"rename from sym_src\n" +
			"rename to sym_dir\n" +
			"diff --git a/sym_dir/evil.txt b/sym_dir/evil.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/sym_dir/evil.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+escape\n",
	)
	if _, err := ApplyWire(ctx, symRenameSrc, nil, renSymThenCreate, DefaultApplyOptions()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath on 100%% rename of symlink then child write, got %v", err)
	}
	createThenRenSym := []byte(
		"diff --git a/sym_dir/evil.txt b/sym_dir/evil.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/sym_dir/evil.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+escape\n" +
			"diff --git a/sym_src b/sym_dir\n" +
			"similarity index 100%\n" +
			"rename from sym_src\n" +
			"rename to sym_dir\n",
	)
	if _, err := ApplyWire(ctx, symRenameSrc, nil, createThenRenSym, DefaultApplyOptions()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath on child write before 100%% symlink rename onto parent, got %v", err)
	}

	// Renaming an existing symlink away (`sym_src -> sym_bak`) vacates `sym_src` so `sym_src/child.txt` succeeds!
	vacateSymWire := []byte(
		"diff --git a/sym_src b/sym_bak\n" +
			"similarity index 100%\n" +
			"rename from sym_src\n" +
			"rename to sym_bak\n" +
			"diff --git a/sym_src/child.txt b/sym_src/child.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/sym_src/child.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+ok\n",
	)
	if _, err := ApplyWire(ctx, symRenameSrc, nil, vacateSymWire, DefaultApplyOptions()); err != nil {
		t.Fatalf("renaming symlink away should permit creating sym_src/child.txt: %v", err)
	}

	// PathSafetyPolicy re-runs once `0120000` mode is resolved from TargetSource (blocking `rename sym_src -> .gitmodules`)!
	noSymGitmodulesOpts := DefaultApplyOptions()
	noSymGitmodulesOpts.PathSafety = PathSafetyPolicyFunc(func(p string, m object.Mode) error {
		if p == ".gitmodules" && m == object.ModeSymlink {
			return errors.New("symlinked .gitmodules refused")
		}
		return nil
	})
	renToGitmodules := []byte(
		"diff --git a/sym_src b/.gitmodules\n" +
			"similarity index 100%\n" +
			"rename from sym_src\n" +
			"rename to .gitmodules\n",
	)
	if _, err := ApplyWire(ctx, symRenameSrc, nil, renToGitmodules, noSymGitmodulesOpts); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected PathSafetyPolicy to reject 100%% symlink rename to .gitmodules, got %v", err)
	}

	// TargetIndexAndFiles refuses writing through an untracked working-tree symlink!
	untrackedSymSrc := MemoryIndexAndFilesTargetSource(nil, map[string]FileState{
		"link": {Present: true, Mode: object.ModeSymlink, Content: []byte("/etc")},
	})
	idxProfileOpts := DefaultApplyOptions()
	idxProfileOpts.TargetProfile = TargetIndexAndFiles
	if _, err := ApplyWire(ctx, untrackedSymSrc, nil, beyondWire, idxProfileOpts); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected TargetIndexAndFiles to reject untracked working symlink traversal, got %v", err)
	}

	// Preimage symlink confinement: deleting symlink `link` does NOT license copying/deleting `link/secret`!
	delSymThenCopyChild := []byte(
		"diff --git a/link b/link\n" +
			"deleted file mode 120000\n" +
			"--- a/link\n" +
			"+++ /dev/null\n" +
			"@@ -1 +0,0 @@\n" +
			"-/etc\n" +
			"diff --git a/link/secret b/leaked.txt\n" +
			"similarity index 100%\n" +
			"copy from link/secret\n" +
			"copy to leaked.txt\n",
	)
	if _, err := ApplyWire(ctx, symSrc, nil, delSymThenCopyChild, DefaultApplyOptions()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath copying preimage child behind deleted symlink, got %v", err)
	}

	// Valid directory-to-symlink replacement (`[new file mode 120000 d, deleted file mode 100644 d/child.txt]`) succeeds!
	dirToSymWire := []byte(
		"diff --git a/d b/d\n" +
			"new file mode 120000\n" +
			"--- /dev/null\n" +
			"+++ b/d\n" +
			"@@ -0,0 +1 @@\n" +
			"+target_path\n" +
			"\\ No newline at end of file\n" +
			"diff --git a/d/child.txt b/d/child.txt\n" +
			"deleted file mode 100644\n" +
			"--- a/d/child.txt\n" +
			"+++ /dev/null\n" +
			"@@ -1,1 +0,0 @@\n" +
			"-old_child\n",
	)
	dirToSymRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"d/child.txt": {Present: true, Mode: object.ModeRegular, Content: []byte("old_child\n")},
	}), nil, dirToSymWire, DefaultApplyOptions())
	if err != nil || len(dirToSymRep.Paths) != 2 {
		t.Fatalf("valid directory-to-symlink replacement failed: (%+v, %v)", dirToSymRep, err)
	}

	// Reverse-ordered `[create sym_src/child.txt, 100% rename sym_src -> sym_bak]` succeeds!
	revOrderVacateSymWire := []byte(
		"diff --git a/sym_src/child.txt b/sym_src/child.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/sym_src/child.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+inside\n" +
			"diff --git a/sym_src b/sym_bak\n" +
			"similarity index 100%\n" +
			"rename from sym_src\n" +
			"rename to sym_bak\n",
	)
	if revVacRep, err := ApplyWire(ctx, symRenameSrc, nil, revOrderVacateSymWire, DefaultApplyOptions()); err != nil || len(revVacRep.Paths) != 2 {
		t.Fatalf("reverse-ordered [create sym_src/child, rename sym_src->sym_bak] failed: (%+v, %v)", revVacRep, err)
	}

	// Creating `link/existing` behind an active symlink fails with ErrUnsafePath ahead of ConditionTargetExists!
	symWithBehindEntry := TargetSourceFunc(func(_ context.Context, _ TargetView, p string) (TargetEntry, error) {
		switch p {
		case "link":
			return TargetEntry{Present: true, Mode: object.ModeSymlink, Content: []byte("/etc")}, nil
		case "link/evil.txt":
			return TargetEntry{Present: true, Mode: object.ModeRegular, Content: []byte("occupied\n")}, nil
		default:
			return TargetEntry{}, nil
		}
	})
	if _, err := ApplyWire(ctx, symWithBehindEntry, nil, beyondWire, DefaultApplyOptions()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath ahead of ConditionTargetExists behind active symlink, got %v", err)
	}

	// Monotonic keptSymlinks: `[create symlink sym_dir, create sym_dir/evil.txt, delete sym_dir]` MUST fail with ErrUnsafePath!
	sandwichSymWire := []byte(
		"diff --git a/sym_dir b/sym_dir\n" +
			"new file mode 120000\n" +
			"--- /dev/null\n" +
			"+++ b/sym_dir\n" +
			"@@ -0,0 +1 @@\n" +
			"+/etc\n" +
			"\\ No newline at end of file\n" +
			"diff --git a/sym_dir/evil.txt b/sym_dir/evil.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/sym_dir/evil.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+pwned\n" +
			"diff --git a/sym_dir b/sym_dir\n" +
			"deleted file mode 120000\n" +
			"--- a/sym_dir\n" +
			"+++ /dev/null\n" +
			"@@ -1 +0,0 @@\n" +
			"-/etc\n" +
			"\\ No newline at end of file\n",
	)
	if _, err := ApplyWire(ctx, MemoryTargetSource(nil), nil, sandwichSymWire, DefaultApplyOptions()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath on [create symlink, write child, delete symlink], got %v", err)
	}

	// 4. Precedence: invalid options/capabilities -> known UnsafePath -> FormatMismatch -> ctx.Err()!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	badOpts := DefaultApplyOptions()
	badOpts.StripComponents = -1
	if _, err := Apply(canceledCtx, symSrc, nil, Patch{}, badOpts); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("expected ErrInvalidApplyOptions ahead of canceled ctx, got %v", err)
	}
	// ApplyWire checks nil TargetSourceFunc and TargetCached-without-index ahead of canceledCtx and malformed wire!
	if _, err := ApplyWire(canceledCtx, TargetSourceFunc(nil), nil, []byte("garbage"), DefaultApplyOptions()); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("expected ErrInvalidApplyOptions for nil TargetSourceFunc ahead of canceledCtx, got %v", err)
	}
	cachedOnlyOpts := DefaultApplyOptions()
	cachedOnlyOpts.TargetProfile = TargetCached
	if _, err := ApplyWire(canceledCtx, MemoryTargetSource(nil), nil, []byte("garbage"), cachedOnlyOpts); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("expected ErrInvalidApplyOptions for TargetCached without index view ahead of canceledCtx, got %v", err)
	}
	if _, err := ApplyWireBytes(canceledCtx, FileState{}, nil, ApplyOptions{TargetProfile: TargetCached, AllowEmpty: true}); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("expected ApplyWireBytes to reject TargetCached ahead of AllowEmpty/canceledCtx, got %v", err)
	}
	if _, err := ApplyWireBytes(canceledCtx, FileState{Path: "../escape", Present: true}, []byte("garbage"), DefaultApplyOptions()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ApplyWireBytes to reject unsafe target.Path ahead of canceledCtx, got %v", err)
	}

	unsafePatch := Patch{
		Files: []FilePatch{{
			Diff: diff.TreeDifference{
				Status: diff.StatusAdded,
				Old:    diff.Side{Present: false, Path: "../bad"},
				New:    diff.Side{Present: true, Path: "../bad", Mode: object.ModeRegular},
			},
		}},
	}
	sha256Reader := newTestObjectReader(object.SHA256)
	if _, err := Apply(canceledCtx, symSrc, sha256Reader, unsafePatch, DefaultApplyOptions()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath ahead of objs FormatMismatchError and canceled ctx, got %v", err)
	}
	// ApplyBytes checks fp UnsafePath ahead of target.ID FormatMismatchError, and Apply checks src/Patch format mismatches!
	sha256ID := computeObjectID(object.SHA256, object.KindBlob, []byte("x"))
	sha1Opts := DefaultApplyOptions()
	sha1Opts.Format = object.SHA1
	if _, err := ApplyBytes(canceledCtx, FileState{Path: "ok.txt", Present: true, ID: sha256ID}, unsafePatch.Files[0], sha1Opts); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ApplyBytes ErrUnsafePath ahead of target.ID FormatMismatchError, got %v", err)
	}
	sha256Opts := DefaultApplyOptions()
	sha256Opts.Format = object.SHA256
	if _, err := Apply(canceledCtx, TreeTargetSource(baseTree, store), nil, Patch{}, sha256Opts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch on SHA-1 TreeTargetSource with SHA-256 opts ahead of canceledCtx, got %v", err)
	}
	if _, err := Apply(canceledCtx, symSrc, nil, Patch{Format: object.SHA256}, sha1Opts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch on SHA-256 Patch with SHA-1 opts ahead of canceledCtx, got %v", err)
	}

	// 5. Empty patch vs all-excluded patch (`REQ-patch-apply-empty`)!
	if _, err := ApplyWire(ctx, MemoryTargetSource(nil), nil, []byte("just commentary\n"), DefaultApplyOptions()); !errors.Is(err, ErrEmptyPatchRefused) {
		t.Fatalf("expected ErrEmptyPatchRefused, got %v", err)
	}
	allowEmptyOpts := DefaultApplyOptions()
	allowEmptyOpts.AllowEmpty = true
	if rep, err := ApplyWire(ctx, MemoryTargetSource(nil), nil, []byte("just commentary\n"), allowEmptyOpts); err != nil || len(rep.Paths) != 0 {
		t.Fatalf("AllowEmpty failed: (%+v, %v)", rep, err)
	}
	exclOpts := DefaultApplyOptions()
	exclOpts.Selection = []PathSelectRule{ExcludePath("*")}
	exclOpts.GlobCompiler = wildmatch.Compiler()
	if rep, err := ApplyWire(ctx, TreeTargetSource(baseTree, store), store, copyWire, exclOpts); err != nil || rep.SkippedCount != 1 || len(rep.Paths) != 0 {
		t.Fatalf("all-excluded patch should succeed without AllowEmpty, got (%+v, %v)", rep, err)
	}

	// 6. ExpectedPostimages mismatch -> ErrPatchNotApplicable(ConditionExpectedPostimageMismatch).
	expOpts := DefaultApplyOptions()
	expOpts.ExpectedPostimages = map[string][]byte{"C.txt": []byte("wrong-postimage\n")}
	_, expErr := ApplyWire(ctx, TreeTargetSource(baseTree, store), store, copyWire, expOpts)
	var na *NotApplicableError
	if !errors.As(expErr, &na) || na.Condition != ConditionExpectedPostimageMismatch {
		t.Fatalf("ExpectedPostimages mismatch err = %v, want ConditionExpectedPostimageMismatch", expErr)
	}
}

func TestIndexProfilesSubmodulesConversionsHunkFilterAndInstallTree(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-hunk-filter",
		"REQ-patch-apply-hunk-validation",
		"REQ-patch-apply-hunk-cancel",
		"REQ-patch-apply-index-profile",
		"REQ-patch-apply-submodules",
		"REQ-patch-apply-conversions",
		"REQ-patch-apply-intent",
		"REQ-patch-apply-check",
		"REQ-patch-apply-install-tree",
		"REQ-patch-apply-install-stale",
		"REQ-patch-apply-guarantee",
		"REQ-patch-apply-cancel",
	)

	ctx := context.Background()

	// 1. TargetIndexAndFiles requires index and working entries to agree, while TargetCached ignores working drift!
	modWire := []byte(
		"diff --git a/f.txt b/f.txt\n" +
			"--- a/f.txt\n" +
			"+++ b/f.txt\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-v1\n" +
			"+v2\n",
	)
	driftedSrc := MemoryIndexAndFilesTargetSource(
		map[string]TargetEntry{
			"f.txt": {Present: true, Mode: object.ModeRegular, Content: []byte("v1\n")},
		},
		map[string]FileState{
			"f.txt": {Present: true, Mode: object.ModeRegular, Content: []byte("v1_dirty_worktree\n")},
		},
	)
	idxOpts := DefaultApplyOptions()
	idxOpts.TargetProfile = TargetIndexAndFiles
	_, idxErr := ApplyWire(ctx, driftedSrc, nil, modWire, idxOpts)
	var na *NotApplicableError
	if !errors.As(idxErr, &na) || na.Condition != ConditionIndexMismatch {
		t.Fatalf("TargetIndexAndFiles drift err = %v, want ConditionIndexMismatch", idxErr)
	}
	cachedOpts := DefaultApplyOptions()
	cachedOpts.TargetProfile = TargetCached
	cachedRep, err := ApplyWire(ctx, driftedSrc, nil, modWire, cachedOpts)
	if err != nil || string(cachedRep.Paths[0].ResultContent) != "v2\n" {
		t.Fatalf("TargetCached should ignore working drift, got (%+v, %v)", cachedRep, err)
	}

	// 2. IntentToAdd sets PathOutcome.IntentToAdd ONLY under TargetFiles when an index view exists!
	createWire := []byte(
		"diff --git a/ita.txt b/ita.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/ita.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+hello\n",
	)
	itaOpts := DefaultApplyOptions()
	itaOpts.IntentToAdd = true
	itaRepFilesWithIdx, err := ApplyWire(ctx, driftedSrc, nil, createWire, itaOpts)
	if err != nil || !itaRepFilesWithIdx.Paths[0].IntentToAdd {
		t.Fatalf("IntentToAdd under TargetFiles+index = (%+v, %v)", itaRepFilesWithIdx, err)
	}
	itaRepNoIdx, err := ApplyWire(ctx, MemoryTargetSource(nil), nil, createWire, itaOpts)
	if err != nil || itaRepNoIdx.Paths[0].IntentToAdd {
		t.Fatalf("IntentToAdd without index should be false, got (%+v, %v)", itaRepNoIdx, err)
	}
	itaCached := itaOpts
	itaCached.TargetProfile = TargetCached
	itaRepCached, err := ApplyWire(ctx, driftedSrc, nil, createWire, itaCached)
	if err != nil || itaRepCached.Paths[0].IntentToAdd {
		t.Fatalf("IntentToAdd under TargetCached should be ignored, got (%+v, %v)", itaRepCached, err)
	}

	// 3. Submodule gitlinks: index-backed verifies old ID and parses new ID; file-only checks directory presence!
	subOldID := computeObjectID(object.SHA1, object.KindCommit, []byte("sub1"))
	subNewID := computeObjectID(object.SHA1, object.KindCommit, []byte("sub2"))
	subWire := []byte(fmt.Sprintf(
		"diff --git a/subm b/subm\n"+
			"index %s..%s 160000\n"+
			"--- a/subm\n"+
			"+++ b/subm\n"+
			"@@ -1 +1 @@\n"+
			"-Subproject commit %s\n"+
			"+Subproject commit %s\n",
		subOldID.String()[:7], subNewID.String()[:7], subOldID, subNewID,
	))
	subIdxSrc := MemoryIndexAndFilesTargetSource(
		map[string]TargetEntry{
			"subm": {Present: true, Mode: object.ModeGitlink, ID: subOldID},
		},
		map[string]FileState{
			"subm/file": {Present: true, Mode: object.ModeRegular, Content: []byte("inside")},
		},
	)
	subRep, err := ApplyWire(ctx, subIdxSrc, nil, subWire, idxOpts)
	if err != nil || subRep.Paths[0].ResultGitlinkID != subNewID {
		t.Fatalf("gitlink index apply = (%+v, %v), want %s", subRep, err, subNewID)
	}
	subFileOnlySrc := MemoryTargetSource(map[string]FileState{
		"subm/file": {Present: true, Mode: object.ModeRegular, Content: []byte("inside")},
	})
	if _, err := ApplyWire(ctx, subFileOnlySrc, nil, subWire, DefaultApplyOptions()); err != nil {
		t.Fatalf("gitlink file-only with directory present failed: %v", err)
	}
	// Under TargetFiles, even when TargetSource has an index view, missing working submodule directory fails!
	subMissingWorkDirSrc := MemoryIndexAndFilesTargetSource(
		map[string]TargetEntry{
			"subm": {Present: true, Mode: object.ModeGitlink, ID: subOldID},
		},
		nil,
	)
	if _, err := ApplyWire(ctx, subMissingWorkDirSrc, nil, subWire, DefaultApplyOptions()); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected TargetFiles gitlink apply to fail when working directory is absent, got %v", err)
	}

	// Ordinary `index <old>..<new> 100644` patch on an executable `100755` target preserves `100755` + ModeWarning!
	execIndexWire := []byte(
		"diff --git a/run.bin b/run.bin\n" +
			"index 1111111..2222222 100644\n" +
			"--- a/run.bin\n" +
			"+++ b/run.bin\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-v1\n" +
			"+v2\n",
	)
	execOut, err := ApplyWireBytes(ctx, FileState{Path: "run.bin", Present: true, Mode: object.ModeExecutable, Content: []byte("v1\n")}, execIndexWire, DefaultApplyOptions())
	if err != nil || execOut.NewMode != object.ModeExecutable || execOut.ModeWarning == "" {
		t.Fatalf("expected index 100644 patch on 100755 file to preserve ModeExecutable + ModeWarning, got (%+v, %v)", execOut, err)
	}

	// ApplyWireBytes with empty target.Path + opts.Directory and split type-change returns final Add outcome!
	dirOpts := DefaultApplyOptions()
	dirOpts.Directory = "pkg/sub"
	dirOut, err := ApplyWireBytes(ctx, FileState{Present: true, Content: []byte("v1\n")}, modWire, dirOpts)
	if err != nil || dirOut.NewPath != "pkg/sub/f.txt" || string(dirOut.ResultContent) != "v2\n" {
		t.Fatalf("ApplyWireBytes(empty target.Path + Directory) = (%+v, %v)", dirOut, err)
	}
	tcFP := FilePatch{
		Diff: diff.TreeDifference{
			Status: diff.StatusTypeChanged,
			Old:    diff.Side{Present: true, Path: "tc.txt", Mode: object.ModeSymlink},
			New:    diff.Side{Present: true, Path: "tc.txt", Mode: object.ModeRegular},
		},
		TypeChangeSplit: true,
		SplitHalves: []FilePatch{
			{
				Diff: diff.TreeDifference{
					Status: diff.StatusDeleted,
					Old:    diff.Side{Present: true, Path: "tc.txt", Mode: object.ModeSymlink},
					New:    diff.Side{Present: false, Path: "tc.txt"},
				},
				Hunks: []Hunk{{
					OldStart: 1, OldCount: 1, NewStart: 0, NewCount: 0,
					Lines: []HunkLine{{Kind: LineRemoved, Text: "old_target", HasNewline: false}},
				}},
			},
			{
				Diff: diff.TreeDifference{
					Status: diff.StatusAdded,
					Old:    diff.Side{Present: false, Path: "tc.txt"},
					New:    diff.Side{Present: true, Path: "tc.txt", Mode: object.ModeRegular},
				},
				Hunks: []Hunk{{
					OldStart: 0, OldCount: 0, NewStart: 1, NewCount: 1,
					Lines: []HunkLine{{Kind: LineAdded, Text: "regular\n", HasNewline: true}},
				}},
			},
		},
	}
	tcOut, err := ApplyBytes(ctx, FileState{Present: true, Mode: object.ModeSymlink, Content: []byte("old_target")}, tcFP, DefaultApplyOptions())
	if err != nil || !tcOut.OldPresent || tcOut.OldMode != object.ModeSymlink ||
		!tcOut.NewPresent || tcOut.NewMode != object.ModeRegular || tcOut.Status != diff.StatusTypeChanged ||
		len(tcOut.Hunks) != 2 || string(tcOut.ResultContent) != "regular\n" {
		t.Fatalf("ApplyBytes(StatusTypeChanged) = (%+v, %v)", tcOut, err)
	}
	// Decoded ApplyBytes on parsed or built non-mode-change FilePatch preserves executable target mode!
	parsedExecMod, err := Parse(ctx, execIndexWire, DefaultParseOptions())
	if err != nil {
		t.Fatal(err)
	}
	execDecodedOut, err := ApplyBytes(ctx, FileState{Path: "run.bin", Present: true, Mode: object.ModeExecutable, Content: []byte("v1\n")}, parsedExecMod.Files[0], DefaultApplyOptions())
	if err != nil || execDecodedOut.NewMode != object.ModeExecutable || execDecodedOut.ModeWarning == "" {
		t.Fatalf("ApplyBytes(parsed non-mode-change) on 100755 failed: (%+v, %v)", execDecodedOut, err)
	}

	// 4. InboundConverter normalizes CRLF working files when patch old side is LF-only!
	crlfSrc := MemoryTargetSource(map[string]FileState{
		"f.txt": {Present: true, Mode: object.ModeRegular, Content: []byte("v1\r\n")},
	})
	convOpts := DefaultApplyOptions()
	convOpts.InboundConverter = diff.InboundConverterFunc(func(_ context.Context, _ string, data []byte) ([]byte, bool, error) {
		norm := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		return norm, !bytes.Equal(norm, data), nil
	})
	convRep, err := ApplyWire(ctx, crlfSrc, nil, modWire, convOpts)
	if err != nil || string(convRep.Paths[0].ResultContent) != "v2\n" {
		t.Fatalf("InboundConverter apply = (%+v, %v)", convRep, err)
	}

	// 5. HunkSelector subset selection, validation of mutated path, and cancellation!
	twoHunkWire := []byte(
		"diff --git a/h.txt b/h.txt\n" +
			"--- a/h.txt\n" +
			"+++ b/h.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			"-a\n" +
			"+A\n" +
			" sep\n" +
			"@@ -4,2 +4,2 @@\n" +
			" sep2\n" +
			"-b\n" +
			"+B\n",
	)
	hSrc := MemoryTargetSource(map[string]FileState{
		"h.txt": {Present: true, Content: []byte("a\nsep\nmid\nsep2\nb\n")},
	})
	selOpts := DefaultApplyOptions()
	selOpts.HunkSelector = HunkSelectorFunc(func(_ context.Context, req HunkSelectionRequest) (HunkSelection, error) {
		fp := req.File
		fp.Hunks = fp.Hunks[1:] // select ONLY hunk #2!
		return HunkSelection{
			Selected:             true,
			Replacement:          fp,
			OriginalHunkOrdinals: []int{2},
		}, nil
	})
	selRep, err := ApplyWire(ctx, hSrc, nil, twoHunkWire, selOpts)
	if err != nil || string(selRep.Paths[0].ResultContent) != "a\nsep\nmid\nsep2\nB\n" || selRep.Paths[0].Hunks[0].OriginalOrdinal != 2 {
		t.Fatalf("HunkSelector subset = (%+v, %v)", selRep, err)
	}

	badPathSelOpts := DefaultApplyOptions()
	badPathSelOpts.HunkSelector = HunkSelectorFunc(func(_ context.Context, req HunkSelectionRequest) (HunkSelection, error) {
		fp := req.File
		fp.Diff.New.Path = "different.txt"
		return HunkSelection{Selected: true, Replacement: fp}, nil
	})
	if _, err := ApplyWire(ctx, hSrc, nil, twoHunkWire, badPathSelOpts); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("expected ErrMalformedPatch when HunkSelector changes path identity, got %v", err)
	}

	// HunkSelector deselecting a rename (`New.Path = Old.Path`) applies hunks in-place on Old.Path!
	renWithHunkWire := []byte(
		"diff --git a/h.txt b/renamed_h.txt\n" +
			"similarity index 50%\n" +
			"rename from h.txt\n" +
			"rename to renamed_h.txt\n" +
			"--- a/h.txt\n" +
			"+++ b/renamed_h.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			"-a\n" +
			"+A\n" +
			" sep\n",
	)
	deselRenOpts := DefaultApplyOptions()
	deselRenOpts.HunkSelector = HunkSelectorFunc(func(_ context.Context, req HunkSelectionRequest) (HunkSelection, error) {
		fp := req.File
		fp.Diff.Status = diff.StatusModified
		fp.Diff.New.Path = fp.Diff.Old.Path
		return HunkSelection{Selected: true, Replacement: fp}, nil
	})
	deselRenRep, err := ApplyWire(ctx, hSrc, nil, renWithHunkWire, deselRenOpts)
	if err != nil || deselRenRep.Paths[0].NewPath != "h.txt" || string(deselRenRep.Paths[0].ResultContent) != "A\nsep\nmid\nsep2\nb\n" {
		t.Fatalf("HunkSelector rename deselection failed: (%+v, %v)", deselRenRep, err)
	}

	// HunkSelector ReplacementWire with Directory and Reverse does NOT double-prepend Directory or double-reverse!
	replWireOpts := DefaultApplyOptions()
	replWireOpts.Directory = "sub"
	replWireOpts.Reverse = true
	replWireOpts.HunkSelector = HunkSelectorFunc(func(ctx context.Context, req HunkSelectionRequest) (HunkSelection, error) {
		fp := req.File
		fp.PreservedWire = nil
		w, fErr := Format(ctx, Patch{Files: []FilePatch{fp}}, DefaultRenderOptions())
		if fErr != nil {
			return HunkSelection{}, fErr
		}
		return HunkSelection{Selected: true, ReplacementWire: w}, nil
	})
	replWireSrc := MemoryTargetSource(map[string]FileState{
		"sub/f.txt": {Present: true, Content: []byte("v2\n")},
	})
	replWireRep, err := ApplyWire(ctx, replWireSrc, nil, modWire, replWireOpts)
	if err != nil || replWireRep.Paths[0].NewPath != "sub/f.txt" || string(replWireRep.Paths[0].ResultContent) != "v1\n" {
		t.Fatalf("HunkSelector ReplacementWire with Directory+Reverse = (%+v, %v)", replWireRep, err)
	}
	// HunkSelector ReplacementWire under StripComponents=2 + Directory="sub" AND deletion deselection StatusModified!
	p2Wire := []byte(
		"diff --git x/y/f.txt x/y/f.txt\n" +
			"--- x/y/f.txt\n" +
			"+++ x/y/f.txt\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-v1\n" +
			"+v2\n",
	)
	p2ReplOpts := DefaultApplyOptions()
	p2ReplOpts.StripComponents = 2
	p2ReplOpts.Directory = "sub"
	p2ReplOpts.HunkSelector = HunkSelectorFunc(func(ctx context.Context, req HunkSelectionRequest) (HunkSelection, error) {
		fp := req.File
		fp.PreservedWire = nil
		w, fErr := Format(ctx, Patch{Files: []FilePatch{fp}}, DefaultRenderOptions())
		if fErr != nil {
			return HunkSelection{}, fErr
		}
		return HunkSelection{Selected: true, ReplacementWire: w}, nil
	})
	p2ReplRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"sub/f.txt": {Present: true, Content: []byte("v1\n")},
	}), nil, p2Wire, p2ReplOpts)
	if err != nil || p2ReplRep.Paths[0].NewPath != "sub/f.txt" || string(p2ReplRep.Paths[0].ResultContent) != "v2\n" {
		t.Fatalf("HunkSelector ReplacementWire with -p2 + Directory = (%+v, %v)", p2ReplRep, err)
	}
	delTwoLineWire := []byte(
		"diff --git a/del.txt b/del.txt\n" +
			"deleted file mode 100644\n" +
			"--- a/del.txt\n" +
			"+++ /dev/null\n" +
			"@@ -1,2 +0,0 @@\n" +
			"-drop\n" +
			"-keep\n",
	)
	deselDelOpts := DefaultApplyOptions()
	deselDelOpts.HunkSelector = HunkSelectorFunc(func(_ context.Context, req HunkSelectionRequest) (HunkSelection, error) {
		fp := req.File
		fp.Diff.New = diff.Side{Present: true, Path: fp.Diff.Old.Path, Mode: fp.Diff.Old.Mode}
		fp.Hunks = []Hunk{{
			OldStart: 1, OldCount: 2, NewStart: 1, NewCount: 1,
			Lines: []HunkLine{
				{Kind: LineRemoved, Text: "drop\n", HasNewline: true},
				{Kind: LineContext, Text: "keep\n", HasNewline: true},
			},
		}}
		return HunkSelection{Selected: true, Replacement: fp}, nil
	})
	deselDelRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"del.txt": {Present: true, Mode: object.ModeRegular, Content: []byte("drop\nkeep\n")},
	}), nil, delTwoLineWire, deselDelOpts)
	if err != nil || deselDelRep.Paths[0].Status != diff.StatusModified || !deselDelRep.Paths[0].NewPresent || string(deselDelRep.Paths[0].ResultContent) != "keep\n" {
		t.Fatalf("HunkSelector deletion deselection = (%+v, %v)", deselDelRep, err)
	}

	// HunkSelector returning zero FilePatch{} (`!Old.Present && !New.Present`) fails as ErrMalformedPatch!
	emptyReplOpts := DefaultApplyOptions()
	emptyReplOpts.HunkSelector = HunkSelectorFunc(func(_ context.Context, _ HunkSelectionRequest) (HunkSelection, error) {
		return HunkSelection{Selected: true, Replacement: FilePatch{}}, nil
	})
	if _, err := ApplyWire(ctx, hSrc, nil, twoHunkWire, emptyReplOpts); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("expected ErrMalformedPatch on both-absent HunkSelection, got %v", err)
	}

	cancelSelOpts := DefaultApplyOptions()
	cancelSelOpts.HunkSelector = HunkSelectorFunc(func(_ context.Context, _ HunkSelectionRequest) (HunkSelection, error) {
		return HunkSelection{}, context.Canceled
	})
	if _, err := ApplyWire(ctx, hSrc, nil, twoHunkWire, cancelSelOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on HunkSelector abort, got %v", err)
	}

	// 6. CheckOnly & StaleApplicationReportError on InstallTree!
	store := newTestObjectReader(object.SHA1)
	bOrig := mustMemBlob(object.SHA1, []byte("v1\n"))
	_ = store.Persist(ctx, bOrig)
	baseTr, _ := object.ModifyTree(ctx, object.SHA1, nil, object.MustNewTreeEdit("f.txt", object.ModeRegular, bOrig))
	_ = store.Persist(ctx, baseTr)

	chkOpts := DefaultApplyOptions()
	chkOpts.CheckOnly = true
	chkRep, err := ApplyWire(ctx, TreeTargetSource(baseTr, store), store, modWire, chkOpts)
	if err != nil || !chkRep.CheckOnly {
		t.Fatalf("CheckOnly failed: (%+v, %v)", chkRep, err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := InstallTree(canceledCtx, object.SHA1, baseTr, store, store, chkRep); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("expected ErrInvalidApplyOptions installing CheckOnly report ahead of canceledCtx, got %v", err)
	}

	// InstallTree handles `[Modify f.txt, Delete f.txt]` sequentially (deleting `f.txt`),
	// and refuses missing `HasResultContent` or conflicted reports (`ConditionThreeWayConflict`)!
	modThenDelWire := []byte(
		"diff --git a/f.txt b/f.txt\n" +
			"--- a/f.txt\n" +
			"+++ b/f.txt\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-v1\n" +
			"+v2\n" +
			"diff --git a/f.txt b/f.txt\n" +
			"deleted file mode 100644\n" +
			"--- a/f.txt\n" +
			"+++ /dev/null\n" +
			"@@ -1,1 +0,0 @@\n" +
			"-v2\n",
	)
	modDelRep, err := ApplyWire(ctx, TreeTargetSource(baseTr, store), store, modThenDelWire, DefaultApplyOptions())
	if err != nil {
		t.Fatalf("ApplyWire([Modify, Delete]): %v", err)
	}
	modDelTree, err := InstallTree(ctx, object.SHA1, baseTr, store, store, modDelRep)
	if err != nil {
		t.Fatalf("InstallTree([Modify, Delete]): %v", err)
	}
	emptyTr, _ := object.NewTree(ctx, object.SHA1, nil)
	if modDelTree.RootID != emptyTr.ID() {
		t.Fatalf("expected [Modify f.txt, Delete f.txt] to leave empty tree %s, got %s", emptyTr.ID(), modDelTree.RootID)
	}

	if _, err := InstallTree(ctx, object.SHA1, baseTr, store, store, ApplicationReport{
		Paths: []PathOutcome{{NewPresent: true, NewPath: "x.txt", NewMode: object.ModeRegular, HasResultContent: false}},
	}); !errors.Is(err, ErrInvalidApplyOptions) {
		t.Fatalf("expected ErrInvalidApplyOptions when NewPresent lacks HasResultContent, got %v", err)
	}
	_, confInstErr := InstallTree(ctx, object.SHA1, baseTr, store, store, ApplicationReport{
		Paths: []PathOutcome{{NewPresent: true, NewPath: "x.txt", NewMode: object.ModeRegular, ThreeWay: ThreeWayStages{Used: true, Clean: false}}},
	})
	if !errors.As(confInstErr, &na) || na.Condition != ConditionThreeWayConflict {
		t.Fatalf("expected ConditionThreeWayConflict installing conflicted report, got %v", confInstErr)
	}

	liveRep, err := ApplyWire(ctx, TreeTargetSource(baseTr, store), store, modWire, DefaultApplyOptions())
	if err != nil {
		t.Fatalf("live ApplyWire: %v", err)
	}
	otherTree, _ := object.NewTree(ctx, object.SHA1, nil)
	beforeCount := len(store.objects)
	if _, err := InstallTree(ctx, object.SHA1, otherTree, store, store, liveRep); !errors.Is(err, ErrStalePlan) {
		t.Fatalf("expected ErrStalePlan on mismatched base tree, got %v", err)
	}
	if len(store.objects) != beforeCount {
		t.Fatalf("failed preflight InstallTree persisted objects (%d -> %d)", beforeCount, len(store.objects))
	}

	// 7. Pre-canceled context stops before reading target entries or persisting objects!
	var targetLookups int
	countingSrc := TargetSourceFunc(func(_ context.Context, _ TargetView, _ string) (TargetEntry, error) {
		targetLookups++
		return TargetEntry{}, nil
	})
	if _, err := ApplyWire(canceledCtx, countingSrc, store, modWire, DefaultApplyOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on pre-canceled ApplyWire, got %v", err)
	}
	if targetLookups != 0 {
		t.Fatalf("pre-canceled ApplyWire performed %d target lookups, want 0", targetLookups)
	}
	if _, err := InstallTree(canceledCtx, object.SHA1, baseTr, store, store, liveRep); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on pre-canceled InstallTree, got %v", err)
	}
	if len(store.objects) != beforeCount {
		t.Fatalf("pre-canceled InstallTree persisted objects (%d -> %d)", beforeCount, len(store.objects))
	}
}

func TestPropertyBuildFormatApplyAndReverseRoundTripRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-result",
		"REQ-patch-apply-reverse",
		"REQ-patch-apply-path-changes",
		"REQ-patch-apply-binary",
		"REQ-patch-apply-install-tree",
		"REQ-patch-apply-live",
	)

	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		store := newTestObjectReader(object.SHA1)
		numPaths := rapid.IntRange(1, 4).Draw(rt, "numPaths")
		var oldEdits, newEdits []object.TreeEdit
		usedOld := make(map[string]bool)
		usedNew := make(map[string]bool)

		for i := 0; i < numPaths; i++ {
			name := fmt.Sprintf("dir%d/file%d.txt", i%2, i)
			kind := rapid.IntRange(0, 4).Draw(rt, "kind")
			lineGen := rapid.SliceOfN(rapid.SampledFrom([]string{"alpha\n", "beta\n", "gamma\n", "delta\n", "eps\n"}), 1, 6)

			switch kind {
			case 0: // modify text
				oldData := []byte(bytes.Join([][]byte{[]byte(rapid.SampledFrom([]string{"h1\n", "h2\n"}).Draw(rt, "h"))}, nil))
				for _, s := range lineGen.Draw(rt, "oldLines") {
					oldData = append(oldData, s...)
				}
				newData := []byte{}
				for _, s := range lineGen.Draw(rt, "newLines") {
					newData = append(newData, s...)
				}
				bOld := mustMemBlob(object.SHA1, oldData)
				bNew := mustMemBlob(object.SHA1, newData)
				_ = store.Persist(ctx, bOld, bNew)
				modeOld := rapid.SampledFrom([]object.Mode{object.ModeRegular, object.ModeExecutable}).Draw(rt, "modeOld")
				modeNew := rapid.SampledFrom([]object.Mode{object.ModeRegular, object.ModeExecutable}).Draw(rt, "modeNew")
				oldEdits = append(oldEdits, object.MustNewTreeEdit(name, modeOld, bOld))
				newEdits = append(newEdits, object.MustNewTreeEdit(name, modeNew, bNew))
				usedOld[name] = true
				usedNew[name] = true

			case 1: // add file
				bNew := mustMemBlob(object.SHA1, []byte("created\nline2\n"))
				_ = store.Persist(ctx, bNew)
				newEdits = append(newEdits, object.MustNewTreeEdit(name, object.ModeRegular, bNew))
				usedNew[name] = true

			case 2: // delete file
				bOld := mustMemBlob(object.SHA1, []byte("deleted\n"))
				_ = store.Persist(ctx, bOld)
				oldEdits = append(oldEdits, object.MustNewTreeEdit(name, object.ModeRegular, bOld))
				usedOld[name] = true

			case 3: // binary modify
				bOld := mustMemBlob(object.SHA1, []byte{0x00, byte(i), 0x01, 0x02})
				bNew := mustMemBlob(object.SHA1, []byte{0x00, byte(i + 1), 0x03, 0x04, 0x05})
				_ = store.Persist(ctx, bOld, bNew)
				oldEdits = append(oldEdits, object.MustNewTreeEdit(name, object.ModeRegular, bOld))
				newEdits = append(newEdits, object.MustNewTreeEdit(name, object.ModeRegular, bNew))
				usedOld[name] = true
				usedNew[name] = true

			case 4: // symlink
				bOld := mustMemBlob(object.SHA1, []byte("targetA"))
				bNew := mustMemBlob(object.SHA1, []byte("targetB"))
				_ = store.Persist(ctx, bOld, bNew)
				oldEdits = append(oldEdits, object.MustNewTreeEdit(name, object.ModeSymlink, bOld))
				newEdits = append(newEdits, object.MustNewTreeEdit(name, object.ModeSymlink, bNew))
				usedOld[name] = true
				usedNew[name] = true
			}
		}

		oldTree, err := object.ModifyTree(ctx, object.SHA1, nil, oldEdits...)
		if err != nil {
			rt.Fatalf("ModifyTree old: %v", err)
		}
		newTree, err := object.ModifyTree(ctx, object.SHA1, nil, newEdits...)
		if err != nil {
			rt.Fatalf("ModifyTree new: %v", err)
		}
		_ = store.Persist(ctx, oldTree, newTree)
		if oldTree.ID() == newTree.ID() {
			return
		}

		var rawDiffs []diff.TreeDifference
		for d, wErr := range diff.WalkTrees(ctx, object.BindReader(oldTree, store).(object.Tree), object.BindReader(newTree, store).(object.Tree), diff.TreeWalkOptions{Shape: diff.ShapeFilesOnly}) {
			if wErr != nil {
				rt.Fatalf("tree.Walk: %v", wErr)
			}
			rawDiffs = append(rawDiffs, d)
		}
		detOpts := diff.DefaultGitDetectionOptions()
		detOpts.Mode = diff.DetectRenames
		runDet := diff.DefaultDetectionOptions()
		runDet.Policy = diff.GitDetectionPolicy(detOpts)
		runDet.Content = diff.ReaderContentSource(store)
		detRep, err := diff.Detect(ctx, rawDiffs, runDet)
		if err != nil {
			rt.Fatalf("detect.Detect: %v", err)
		}
		diffs := detRep.Differences

		bOpts := DefaultBuildOptions()
		bOpts.Render.Format = object.SHA1
		bOpts.Source = diff.ReaderContentSource(store)
		bOpts.Render.FullIndex = true
		bOpts.Render.BinaryPayload = true
		p, err := Build(ctx, diffs, bOpts)
		if err != nil {
			rt.Fatalf("Build: %v", err)
		}
		rOpts := DefaultRenderOptions()
		rOpts.Format = object.SHA1
		rOpts.FullIndex = true
		rOpts.BinaryPayload = true
		rOpts.Abbreviator = object.FullIDAbbreviator(object.SHA1)
		wire, err := Format(ctx, p, rOpts)
		if err != nil {
			rt.Fatalf("Format: %v", err)
		}

		appOpts := DefaultApplyOptions()
		appOpts.AllowEmpty = true
		fwdRep, err := ApplyWire(ctx, TreeTargetSource(oldTree, store), store, wire, appOpts)
		if err != nil {
			rt.Fatalf("ApplyWire forward failed: %v\nwire:\n%s", err, wire)
		}
		fwdTree, err := InstallTree(ctx, object.SHA1, oldTree, store, store, fwdRep)
		if err != nil {
			rt.Fatalf("InstallTree forward failed: %v", err)
		}
		if fwdTree.RootID != newTree.ID() {
			rt.Fatalf("forward RootID = %s, want %s\nwire:\n%s", fwdTree.RootID, newTree.ID(), wire)
		}

		revOpts := appOpts
		revOpts.Reverse = true
		revRep, err := ApplyWire(ctx, TreeTargetSource(newTree, store), store, wire, revOpts)
		if err != nil {
			rt.Fatalf("ApplyWire reverse failed: %v\nwire:\n%s", err, wire)
		}
		revTree, err := InstallTree(ctx, object.SHA1, newTree, store, store, revRep)
		if err != nil {
			rt.Fatalf("InstallTree reverse failed: %v", err)
		}
		if revTree.RootID != oldTree.ID() {
			rt.Fatalf("reverse RootID = %s, want %s\nwire:\n%s", revTree.RootID, oldTree.ID(), wire)
		}
	})
}
