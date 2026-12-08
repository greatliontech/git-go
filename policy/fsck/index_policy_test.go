package fsck_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestIndexEntryValidatorAndPolicy(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-paths", "REQ-index-change-set-valid")

	defOpts := fsck.DefaultIndexPathOptions()
	if !defOpts.ProtectHFS || !defOpts.ProtectNTFS {
		t.Fatalf("DefaultOptions() = %+v, want both ProtectHFS and ProtectNTFS true", defOpts)
	}
	zeroOpts := fsck.IndexPathOptions{}
	if zeroOpts.ProtectHFS || zeroOpts.ProtectNTFS {
		t.Fatalf("Options{} = %+v, want both ProtectHFS and ProtectNTFS false", zeroOpts)
	}

	var validator index.EntryValidator = fsck.IndexEntryValidator{}
	oid, err := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}

	rejected := []struct {
		name  string
		path  string
		mode  object.Mode
		stage index.Stage
	}{
		{name: "ASCII .git root", path: ".git", mode: object.ModeRegular, stage: index.StageMerged},
		{name: "ASCII case-folded .GiT nested", path: "sub/.GiT/config", mode: object.ModeRegular, stage: index.StageOurs},
		{name: "ASCII .GIT sparse dir", path: "sub/.GIT/", mode: object.ModeDir, stage: index.StageMerged},
		{name: "HFS+ zero-width .git", path: "a/.g\u200cit/HEAD", mode: object.ModeRegular, stage: index.StageMerged},
		{name: "HFS+ BOM .git", path: "\ufeff.git/index", mode: object.ModeRegular, stage: index.StageMerged},
		{name: "NTFS .git trailing dot", path: "dir/.git./config", mode: object.ModeRegular, stage: index.StageMerged},
		{name: "NTFS git~1 shortname", path: "GIT~1/hooks/post-checkout", mode: object.ModeExecutable, stage: index.StageMerged},
		{name: "NTFS .git alternate stream", path: ".git:$DATA", mode: object.ModeRegular, stage: index.StageMerged},
		{name: "NTFS backslash .git", path: `sub\.git`, mode: object.ModeRegular, stage: index.StageMerged},
		{name: "ASCII symlink .gitmodules", path: ".GITMODULES", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "ASCII symlink .gitattributes", path: "dir/.gitattributes", mode: object.ModeSymlink, stage: index.StageTheirs},
		{name: "ASCII symlink .gitignore", path: ".GitIgnore", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "HFS+ symlink .gitmodules", path: ".git\u200cmodules", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "HFS+ symlink .gitattributes", path: ".git\u200dattributes", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "HFS+ symlink .gitignore", path: ".git\ufeffignore", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "NTFS symlink .gitmodules.", path: ".gitmodules.", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "NTFS symlink GITMOD~1", path: "GITMOD~1", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "NTFS symlink GI7EBA~1", path: "GI7EBA~1", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "NTFS symlink backslash .gitmodules", path: `sub\.gitmodules`, mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "NTFS symlink GITATT~1", path: "dir/GITATT~1", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "NTFS symlink GI7D29~1", path: "dir/GI7D29~1", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "NTFS symlink GITIGN~1", path: "dir/GITIGN~1", mode: object.ModeSymlink, stage: index.StageMerged},
		{name: "NTFS symlink GI250A~1", path: "dir/GI250A~1", mode: object.ModeSymlink, stage: index.StageMerged},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			err := validator.ValidateEntry(tc.path, tc.mode, tc.stage)
			var ie *index.InvalidEntryError
			if !errors.Is(err, index.ErrInvalidEntry) || !errors.As(err, &ie) {
				t.Fatalf("got %v, want *index.InvalidEntryError", err)
			}
			if ie.Path != tc.path || ie.Stage != tc.stage {
				t.Fatalf("InvalidEntryError = %+v, want Path=%q Stage=%d", ie, tc.path, tc.stage)
			}
		})
	}

	// Non-symlink modes (regular 100644, executable 100755) ARE allowed on .gitmodules, .gitattributes, and .gitignore.
	allowed := []index.Entry{
		{Path: ".gitmodules", Mode: object.ModeRegular, ID: oid, Stage: index.StageMerged},
		{Path: "sub/.gitattributes", Mode: object.ModeRegular, ID: oid, Stage: index.StageMerged},
		{Path: "sub/.gitignore", Mode: object.ModeExecutable, ID: oid, Stage: index.StageMerged},
		{Path: "GITMOD~1", Mode: object.ModeRegular, ID: oid, Stage: index.StageMerged},
		{Path: "GI7EBA~1", Mode: object.ModeRegular, ID: oid, Stage: index.StageMerged},
		{Path: ".git\u200cmodules", Mode: object.ModeRegular, ID: oid, Stage: index.StageMerged},
		{Path: ".github/workflows/ci.yml", Mode: object.ModeSymlink, ID: oid, Stage: index.StageMerged},
	}
	for _, e := range allowed {
		if err := index.ValidateEntry(e, object.SHA1, false, validator); err != nil {
			t.Fatalf("expected %q (mode %06o) to be allowed, got %v", e.Path, e.Mode, err)
		}
	}
}

func TestNewIndexEntryValidatorOptionsToggling(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-paths", "REQ-index-change-set-valid")

	bothDefault := fsck.NewIndexEntryValidator(fsck.DefaultIndexPathOptions())
	onlyHFS := fsck.NewIndexEntryValidator(fsck.IndexPathOptions{ProtectHFS: true, ProtectNTFS: false})
	onlyNTFS := fsck.NewIndexEntryValidator(fsck.IndexPathOptions{ProtectHFS: false, ProtectNTFS: true})
	zeroNeither := fsck.NewIndexEntryValidator(fsck.IndexPathOptions{})

	// 1. ASCII case-folded .git and symlink .gitmodules/.gitattributes/.gitignore are ALWAYS rejected,
	// even under zero-value Options{}.
	for _, v := range []index.EntryValidator{bothDefault, onlyHFS, onlyNTFS, zeroNeither} {
		if err := v.ValidateEntry("a/.GiT/b", object.ModeRegular, index.StageMerged); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("expected ASCII .GiT to be rejected, got %v", err)
		}
		if err := v.ValidateEntry(".GitModules", object.ModeSymlink, index.StageMerged); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("expected ASCII symlink .GitModules to be rejected, got %v", err)
		}
		if err := v.ValidateEntry(".GitAttributes", object.ModeSymlink, index.StageMerged); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("expected ASCII symlink .GitAttributes to be rejected, got %v", err)
		}
		if err := v.ValidateEntry(".GitIgnore", object.ModeSymlink, index.StageMerged); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("expected ASCII symlink .GitIgnore to be rejected, got %v", err)
		}
	}

	// 2. HFS+ zero-width / BOM spellings follow ProtectHFS.
	for _, hfsEntry := range []struct {
		path string
		mode object.Mode
	}{
		{path: ".g\u200cit/config", mode: object.ModeRegular},
		{path: "\ufeff.git/index", mode: object.ModeRegular},
		{path: ".git\u200cmodules", mode: object.ModeSymlink},
		{path: ".git\u200cattributes", mode: object.ModeSymlink},
		{path: ".git\u200cignore", mode: object.ModeSymlink},
	} {
		if err := bothDefault.ValidateEntry(hfsEntry.path, hfsEntry.mode, index.StageMerged); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("bothDefault must reject HFS %q: %v", hfsEntry.path, err)
		}
		if err := onlyHFS.ValidateEntry(hfsEntry.path, hfsEntry.mode, index.StageMerged); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("onlyHFS must reject HFS %q: %v", hfsEntry.path, err)
		}
		if err := onlyNTFS.ValidateEntry(hfsEntry.path, hfsEntry.mode, index.StageMerged); err != nil {
			t.Fatalf("onlyNTFS must allow HFS-only %q, got %v", hfsEntry.path, err)
		}
		if err := zeroNeither.ValidateEntry(hfsEntry.path, hfsEntry.mode, index.StageMerged); err != nil {
			t.Fatalf("zeroNeither must allow HFS-only %q, got %v", hfsEntry.path, err)
		}
	}

	// 3. NTFS spellings follow ProtectNTFS.
	for _, ntfsEntry := range []struct {
		path string
		mode object.Mode
	}{
		{path: ".git./config", mode: object.ModeRegular},
		{path: "GIT~1/config", mode: object.ModeRegular},
		{path: `sub\.git`, mode: object.ModeRegular},
		{path: "GITMOD~1", mode: object.ModeSymlink},
		{path: "GI7EBA~1", mode: object.ModeSymlink},
		{path: ".gitmodules.", mode: object.ModeSymlink},
		{path: `sub\.gitmodules`, mode: object.ModeSymlink},
		{path: "GITATT~1", mode: object.ModeSymlink},
		{path: "GI7D29~1", mode: object.ModeSymlink},
		{path: "GITIGN~1", mode: object.ModeSymlink},
		{path: "GI250A~1", mode: object.ModeSymlink},
	} {
		if err := bothDefault.ValidateEntry(ntfsEntry.path, ntfsEntry.mode, index.StageMerged); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("bothDefault must reject NTFS %q: %v", ntfsEntry.path, err)
		}
		if err := onlyNTFS.ValidateEntry(ntfsEntry.path, ntfsEntry.mode, index.StageMerged); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("onlyNTFS must reject NTFS %q: %v", ntfsEntry.path, err)
		}
		if err := onlyHFS.ValidateEntry(ntfsEntry.path, ntfsEntry.mode, index.StageMerged); err != nil {
			t.Fatalf("onlyHFS must allow NTFS-only %q, got %v", ntfsEntry.path, err)
		}
		if err := zeroNeither.ValidateEntry(ntfsEntry.path, ntfsEntry.mode, index.StageMerged); err != nil {
			t.Fatalf("zeroNeither must allow NTFS-only %q, got %v", ntfsEntry.path, err)
		}
	}

	// 4. Combined HFS+NTFS paths:
	// - Single segment ".g\u200cit." mixes an HFS+ ignorable codepoint with an NTFS trailing dot; HFS+ and NTFS predicates evaluate each segment independently without composing both normalizations.
	// - Multi-segment ".g\u200cit/.git." contains both an HFS segment and an NTFS segment (rejected if either flag is set; allowed only under zeroNeither).
	// - Backslash `sub\.gitattributes` is allowed even on symlink because backslash segment splitting applies only to `.git` and `.gitmodules`, not `.gitattributes` or `.gitignore`.
	for name, v := range map[string]index.EntryValidator{
		"bothDefault": bothDefault,
		"onlyHFS":     onlyHFS,
		"onlyNTFS":    onlyNTFS,
		"zeroNeither": zeroNeither,
	} {
		if err := v.ValidateEntry(".g\u200cit.", object.ModeRegular, index.StageMerged); err != nil {
			t.Fatalf("%s unexpectedly rejected hybrid single-segment .g\\u200cit.: %v", name, err)
		}
		if err := v.ValidateEntry(`sub\.gitattributes`, object.ModeSymlink, index.StageMerged); err != nil {
			t.Fatalf("%s unexpectedly rejected backslash .gitattributes: %v", name, err)
		}
	}
	for name, v := range map[string]index.EntryValidator{
		"bothDefault": bothDefault,
		"onlyHFS":     onlyHFS,
		"onlyNTFS":    onlyNTFS,
	} {
		if err := v.ValidateEntry(".g\u200cit/.git.", object.ModeRegular, index.StageMerged); !errors.Is(err, index.ErrInvalidEntry) {
			t.Fatalf("%s must reject multi-segment HFS+NTFS path: %v", name, err)
		}
	}
	if err := zeroNeither.ValidateEntry(".g\u200cit/.git.", object.ModeRegular, index.StageMerged); err != nil {
		t.Fatalf("zeroNeither must allow multi-segment HFS+NTFS path: %v", err)
	}

	// 5. Non-ASCII Unicode case-fold lookalikes (Latin Long S '\u017f', dotted I '\u0130', dotless i '\u0131')
	// must NOT be folded to ASCII 's'/'i' because path-protection case folding is strictly ASCII-only.
	for _, nonASCII := range []struct {
		path string
		mode object.Mode
	}{
		{".gitmodule\u017f", object.ModeSymlink},
		{".gitattribute\u017f", object.ModeSymlink},
		{".g\u0130t", object.ModeRegular},
		{".g\u0131t", object.ModeRegular},
	} {
		for name, v := range map[string]index.EntryValidator{
			"bothDefault": bothDefault,
			"onlyHFS":     onlyHFS,
			"onlyNTFS":    onlyNTFS,
			"zeroNeither": zeroNeither,
		} {
			if err := v.ValidateEntry(nonASCII.path, nonASCII.mode, index.StageMerged); err != nil {
				t.Fatalf("%s unexpectedly rejected non-ASCII Unicode fold lookalike %q: %v", name, nonASCII.path, err)
			}
		}
	}
}

func TestRapidIndexEntryValidatorProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-index-paths", "REQ-index-change-set-valid")

	segments := []string{
		"src",
		"README.md",
		".git",
		".GiT",
		".g\u200cit",
		".git.",
		"git~1",
		".g\u200cit.",
		".gitmodules",
		".GITMODULES",
		".git\u200cmodules",
		".gitmodule\u017f",
		".gitattribute\u017f",
		".g\u0130t",
		"GITMOD~1",
		"GI7EBA~1",
		`sub\.gitmodules`,
		".gitattributes",
		".git\u200cattributes",
		"GITATT~1",
		"GI7D29~1",
		".gitignore",
		".git\u200cignore",
		"GITIGN~1",
		"GI250A~1",
		".github",
	}
	modes := []object.Mode{
		object.ModeRegular,
		object.ModeExecutable,
		object.ModeSymlink,
		object.ModeGitlink,
	}

	vBoth := fsck.NewIndexEntryValidator(fsck.DefaultIndexPathOptions())
	vHFS := fsck.NewIndexEntryValidator(fsck.IndexPathOptions{ProtectHFS: true, ProtectNTFS: false})
	vNTFS := fsck.NewIndexEntryValidator(fsck.IndexPathOptions{ProtectHFS: false, ProtectNTFS: true})
	vNone := fsck.NewIndexEntryValidator(fsck.IndexPathOptions{})

	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 3).Draw(t, "n")
		var path string
		for i := range n {
			seg := rapid.SampledFrom(segments).Draw(t, "seg")
			if i == 0 {
				path = seg
			} else {
				path += "/" + seg
			}
		}
		mode := rapid.SampledFrom(modes).Draw(t, "mode")
		stage := index.Stage(rapid.Uint8Range(0, 3).Draw(t, "stage"))

		errFunc := fsck.ValidateIndexEntryPolicy(path, mode, stage)
		errStruct := (fsck.IndexEntryValidator{}).ValidateEntry(path, mode, stage)
		errBoth := vBoth.ValidateEntry(path, mode, stage)
		if (errFunc == nil) != (errStruct == nil) || (errFunc == nil) != (errBoth == nil) {
			t.Fatalf("default validators disagreed on (%q, %06o): func=%v struct=%v both=%v", path, mode, errFunc, errStruct, errBoth)
		}

		// Monotonicity: any path rejected under a weaker protection set must also be rejected under stronger sets.
		errHFS := vHFS.ValidateEntry(path, mode, stage)
		errNTFS := vNTFS.ValidateEntry(path, mode, stage)
		errNone := vNone.ValidateEntry(path, mode, stage)

		if errNone != nil && (errHFS == nil || errNTFS == nil || errBoth == nil) {
			t.Fatalf("monotonicity violated from vNone on (%q, %06o)", path, mode)
		}
		if (errHFS != nil || errNTFS != nil) && errBoth == nil {
			t.Fatalf("vBoth must equal union of vHFS and vNTFS on (%q, %06o): hfs=%v ntfs=%v both=%v", path, mode, errHFS, errNTFS, errBoth)
		}
		if errHFS == nil && errNTFS == nil && errBoth != nil {
			t.Fatalf("vBoth rejected (%q, %06o) that both vHFS and vNTFS allowed: %v", path, mode, errBoth)
		}

		// Mode monotonicity: symlink check is strictly stronger than or equal to regular mode check.
		errReg := fsck.ValidateIndexEntryPolicy(path, object.ModeRegular, stage)
		errSym := fsck.ValidateIndexEntryPolicy(path, object.ModeSymlink, stage)
		if errReg != nil && errSym == nil {
			t.Fatalf("regular rejected %q (%v) while symlink allowed it", path, errReg)
		}
	})
}
