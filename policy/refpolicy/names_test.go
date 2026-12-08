package refpolicy_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestNameValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reference-name-valid")

	valid := []string{
		"HEAD",
		"ORIG_HEAD",
		"CHERRY_PICK_HEAD",
		"REVERT_HEAD",
		"AUTO_MERGE",
		"BISECT_EXPECTED_REV",
		"NOTES_MERGE_PARTIAL",
		"NOTES_MERGE_REF",
		"MERGE_AUTOSTASH",
		"CUSTOM-ROOT_HEAD",
		"refs/heads/main",
		"refs/heads/feature/sub-1",
		"refs/tags/v1.0.0",
		"refs/tags/@",
		"refs/heads/a@b",
		"refs/worktree/foo",
		"refs/bisect/bad",
		"refs/rewritten/abc",
	}
	for _, s := range valid {
		n, err := refpolicy.ParseName(s)
		if err != nil || !refpolicy.IsValidRefName(s) || n.String() != s {
			t.Fatalf("ParseName(%q) = (%v, %v), want valid", s, n, err)
		}
		if got := refpolicy.MustName(s); got != n {
			t.Fatalf("MustName(%q) = %v, want %v", s, got, n)
		}
	}

	invalid := []string{
		"",
		"@",
		"FETCH_HEAD",
		"MERGE_HEAD",
		"FOO",
		"foo",
		"HEAD1",
		"lower_HEAD",
		"worktrees/wt1/HEAD",
		"main-worktree/HEAD",
		"heads/main",
		"/refs/heads/main",
		"refs/heads/main/",
		"refs/heads/main.",
		"refs/heads//main",
		"refs/heads/.hidden",
		"refs/heads/branch.lock",
		"refs/heads/branch.lock/sub",
		"refs/heads/a..b",
		"refs/heads/a b",
		"refs/heads/a:b",
		"refs/heads/a?b",
		"refs/heads/a[b",
		"refs/heads/a\\b",
		"refs/heads/a^b",
		"refs/heads/a~b",
		"refs/heads/a*b",
		"refs/heads/a@{0}",
		"refs/heads/a\x00b",
		"refs/heads/a\x1fb",
		"refs/heads/a\x7fb",
	}
	for _, s := range invalid {
		var invErr *reference.InvalidNameError
		_, err := refpolicy.ParseName(s)
		if !errors.Is(err, reference.ErrInvalidName) || !errors.As(err, &invErr) || invErr.Name != s {
			t.Fatalf("ParseName(%q) = %v, want *InvalidNameError", s, err)
		}
		if refpolicy.IsValidRefName(s) {
			t.Fatalf("IsValidRefName(%q) = true, want false", s)
		}
	}

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = refpolicy.MustName("FOO")
	}()
	if !panicked {
		t.Fatal("MustName(FOO) did not panic")
	}

	// Root-name classification.
	for _, wantRoot := range []string{
		"HEAD", "ORIG_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD",
		"AUTO_MERGE", "BISECT_EXPECTED_REV", "NOTES_MERGE_PARTIAL",
		"NOTES_MERGE_REF", "MERGE_AUTOSTASH", "_HEAD", "A-B_HEAD",
	} {
		if !refpolicy.IsRootName(wantRoot) {
			t.Fatalf("IsRootName(%q) = false, want true", wantRoot)
		}
	}
	for _, notRoot := range []string{
		"", "FETCH_HEAD", "MERGE_HEAD", "FOO", "BISECT_LOG",
		"HEAD_EXTRA", "a_HEAD", "1_HEAD", "refs/heads/main", "worktrees/wt1/HEAD",
	} {
		if refpolicy.IsRootName(notRoot) {
			t.Fatalf("IsRootName(%q) = true, want false", notRoot)
		}
	}

	// Private vs shared classification.
	if !refpolicy.IsPrivateName(refpolicy.MustName("HEAD")) ||
		!refpolicy.IsPrivateName(refpolicy.MustName("ORIG_HEAD")) ||
		!refpolicy.IsPrivateName(refpolicy.MustName("refs/bisect/bad")) ||
		!refpolicy.IsPrivateName(refpolicy.MustName("refs/worktree/x")) ||
		!refpolicy.IsPrivateName(refpolicy.MustName("refs/rewritten/x")) ||
		!refpolicy.IsPrivateRaw("HEAD") ||
		!refpolicy.IsPrivateRaw("refs/bisect/bad") {
		t.Fatal("expected private classification")
	}
	if refpolicy.IsPrivateName(refpolicy.MustName("refs/bisect")) ||
		refpolicy.IsPrivateName(refpolicy.MustName("refs/worktree")) ||
		refpolicy.IsPrivateName(refpolicy.MustName("refs/rewritten")) ||
		refpolicy.IsPrivateName(refpolicy.MustName("refs/heads/main")) ||
		refpolicy.IsPrivateRaw("refs/heads/main") ||
		refpolicy.IsPrivateRaw("FETCH_HEAD") {
		t.Fatal("expected shared/non-private classification")
	}

	// Worktree qualification stripping.
	wtCases := []struct {
		raw   string
		wtID  string
		inner string
		qual  bool
	}{
		{raw: "worktrees/wt1/HEAD", wtID: "wt1", inner: "HEAD", qual: true},
		{raw: "worktrees/wt-1/refs/bisect/bad", wtID: "wt-1", inner: "refs/bisect/bad", qual: true},
		{raw: "main-worktree/HEAD", wtID: "", inner: "HEAD", qual: true},
		{raw: "main-worktree/refs/heads/main", wtID: "", inner: "refs/heads/main", qual: true},
		{raw: "main-worktree/", wtID: "", inner: "main-worktree/", qual: false},
		{raw: "worktrees//HEAD", wtID: "", inner: "worktrees//HEAD", qual: false},
		{raw: "worktrees/./HEAD", wtID: "", inner: "worktrees/./HEAD", qual: false},
		{raw: "worktrees/../HEAD", wtID: "", inner: "worktrees/../HEAD", qual: false},
		{raw: "worktrees/wt1/", wtID: "", inner: "worktrees/wt1/", qual: false},
		{raw: "worktrees/wt1", wtID: "", inner: "worktrees/wt1", qual: false},
		{raw: "refs/heads/main", wtID: "", inner: "refs/heads/main", qual: false},
		{raw: "HEAD", wtID: "", inner: "HEAD", qual: false},
	}
	for _, tc := range wtCases {
		wtID, inner, qual := refpolicy.StripWorktreeQualification(tc.raw)
		if wtID != tc.wtID || inner != tc.inner || qual != tc.qual {
			t.Fatalf("StripWorktreeQualification(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.raw, wtID, inner, qual, tc.wtID, tc.inner, tc.qual)
		}
	}

	// Native syntax & packed-refs syntax.
	if refpolicy.IsValidNativeRefSyntax("@", true) || refpolicy.IsValidNativeRefSyntax("@", false) {
		t.Fatal("IsValidNativeRefSyntax(\"@\", *) = true, want false")
	}
	if !refpolicy.IsValidNativeRefSyntax("FOO", true) || refpolicy.IsValidNativeRefSyntax("FOO", false) {
		t.Fatal("IsValidNativeRefSyntax(\"FOO\") one-level mismatch")
	}
	if !refpolicy.IsValidNativeRefSyntax("foo", true) || refpolicy.IsValidNativeRefSyntax("foo", false) {
		t.Fatal("IsValidNativeRefSyntax(\"foo\") one-level mismatch")
	}
	if !refpolicy.IsValidPackedRefName("refs/tags/@") ||
		!refpolicy.IsValidPackedRefName("refs/heads/main") ||
		!refpolicy.IsValidPackedRefName("channels/stable") ||
		refpolicy.IsValidPackedRefName("@") ||
		refpolicy.IsValidPackedRefName("HEAD") ||
		refpolicy.IsValidPackedRefName("FOO") ||
		refpolicy.IsValidPackedRefName("refs/heads/bad..name") {
		t.Fatal("IsValidPackedRefName classification mismatch")
	}

	// IsReferenceMember, IsGitDirMember, and IsSymlinkRefTarget.
	for _, wantTrue := range []string{"HEAD", "ORIG_HEAD", "AUTO_MERGE", "refs/heads/main", "refs/x"} {
		if !refpolicy.IsReferenceMember(wantTrue) {
			t.Fatalf("IsReferenceMember(%q) = false, want true", wantTrue)
		}
	}
	for _, wantFalse := range []string{"", "FOO", "FETCH_HEAD", "MERGE_HEAD", "logs/HEAD", "objects/info/alternates"} {
		if refpolicy.IsReferenceMember(wantFalse) {
			t.Fatalf("IsReferenceMember(%q) = true, want false", wantFalse)
		}
	}
	if !refpolicy.IsGitDirMember("refs", true) ||
		!refpolicy.IsGitDirMember("refs/heads", true) ||
		refpolicy.IsGitDirMember("refsx", true) ||
		refpolicy.IsGitDirMember("objects", true) ||
		refpolicy.IsGitDirMember("hooks", true) ||
		!refpolicy.IsGitDirMember("HEAD", false) ||
		!refpolicy.IsGitDirMember("refs/heads/main", false) ||
		refpolicy.IsGitDirMember("refs", false) ||
		refpolicy.IsGitDirMember("config", false) ||
		refpolicy.IsGitDirMember("FETCH_HEAD", false) {
		t.Fatal("IsGitDirMember classification mismatch")
	}
	if !refpolicy.IsSymlinkRefTarget("refs/heads/main") ||
		refpolicy.IsSymlinkRefTarget("HEAD") ||
		refpolicy.IsSymlinkRefTarget("channels/stable") ||
		refpolicy.IsSymlinkRefTarget("refs/heads/bad..name") {
		t.Fatal("IsSymlinkRefTarget classification mismatch")
	}
}

func TestNameRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.OneOf(
			rapid.Just("HEAD"),
			rapid.Just("ORIG_HEAD"),
			rapid.Just("FETCH_HEAD"),
			rapid.Just("MERGE_HEAD"),
			rapid.Just("@"),
			rapid.Just("refs/heads/main"),
			rapid.Just("refs/tags/@"),
			rapid.Just("refs/worktree/topic"),
			rapid.Just("//refs///heads//topic"),
			rapid.Just("refs/heads/bad..name"),
			rapid.Just("refs/heads/branch.lock"),
			rapid.Just("refs/heads/a@{0}"),
			rapid.Just("config"),
			rapid.Just("objects/info/alternates"),
			rapid.StringMatching(`[A-Za-z0-9./_:@?\[\\^~*-]{0,32}`),
			rapid.String(),
		).Draw(rt, "raw")

		parsed, err := refpolicy.ParseName(raw)
		valid := refpolicy.IsValidRefName(raw)
		if (err == nil) != valid {
			rt.Fatalf("ParseName(%q) err=%v != IsValidRefName=%v", raw, err, valid)
		}
		if err == nil {
			if parsed.String() != raw {
				rt.Fatalf("ParseName(%q) = %q", raw, parsed)
			}
			if got := refpolicy.MustName(raw); got != parsed {
				rt.Fatalf("MustName(%q) = %q, want %q", raw, got, parsed)
			}
		} else if !errors.Is(err, reference.ErrInvalidName) {
			rt.Fatalf("ParseName(%q) err=%v, want ErrInvalidName", raw, err)
		}

		wantValid := refpolicy.IsRootName(raw) || (strings.HasPrefix(raw, "refs/") && refpolicy.IsValidNativeRefSyntax(raw, false))
		if valid != wantValid {
			rt.Fatalf("IsValidRefName(%q) = %v, want %v", raw, valid, wantValid)
		}

		if refpolicy.IsValidNativeRefSyntax(raw, false) && !refpolicy.IsValidNativeRefSyntax(raw, true) {
			rt.Fatalf("multi-level valid syntax %q rejected when allowOnelevel=true", raw)
		}
		if refpolicy.IsValidPackedRefName(raw) != refpolicy.IsValidNativeRefSyntax(raw, false) {
			rt.Fatalf("IsValidPackedRefName(%q) disagrees with IsValidNativeRefSyntax(raw, false)", raw)
		}
		if refpolicy.IsSymlinkRefTarget(raw) != (strings.HasPrefix(raw, "refs/") && valid) {
			rt.Fatalf("IsSymlinkRefTarget(%q) mismatch", raw)
		}
		if refpolicy.IsGitDirMember(raw, false) != refpolicy.IsReferenceMember(raw) {
			rt.Fatalf("IsGitDirMember(%q, false) != IsReferenceMember", raw)
		}
		if n, nErr := reference.NewName(raw); nErr == nil {
			if refpolicy.IsPrivateName(n) != refpolicy.IsPrivateRaw(raw) {
				rt.Fatalf("IsPrivateName(%q) != IsPrivateRaw(%q)", raw, raw)
			}
		}

		wtID := rapid.OneOf(
			rapid.Just("."),
			rapid.Just(".."),
			rapid.StringMatching(`[a-zA-Z0-9_-]{1,10}`),
		).Draw(rt, "wtID")
		inner := rapid.StringMatching(`(HEAD|refs/heads/[a-z0-9_-]{1,8})`).Draw(rt, "inner")
		gotID, gotInner, qual := refpolicy.StripWorktreeQualification("worktrees/" + wtID + "/" + inner)
		if wtID == "." || wtID == ".." {
			if qual {
				rt.Fatalf("StripWorktreeQualification admitted dot worktree ID %q", wtID)
			}
		} else if !qual || gotID != wtID || gotInner != inner {
			rt.Fatalf("StripWorktreeQualification(worktrees/%s/%s) = (%q, %q, %v)", wtID, inner, gotID, gotInner, qual)
		}
	})
}

func TestLayoutPredicatesAndWorktreeRouting(t *testing.T) {
	t.Parallel()

	metaTrue := []string{
		"config",
		"config.worktree",
		"index",
		"sharedindex.0123456789abcdef",
		"sharedindex.abc/sub",
		"packed-refs",
		"objects/pack/pack-1.idx",
		"reftable/tables.list",
		"worktrees/wt1/HEAD",
		"logs/HEAD",
		"info/refs",
		"hooks/pre-commit",
		"FETCH_HEAD",
		"MERGE_HEAD",
		"COMMIT_EDITMSG",
		"BISECT_LOG",
		"BISECT_RESET_WHEN_FOUND",
	}
	for _, p := range metaTrue {
		if !refpolicy.IsGitDirMetadataPath(p) {
			t.Fatalf("IsGitDirMetadataPath(%q) = false, want true", p)
		}
	}

	metaFalse := []string{
		"",
		"HEAD",
		"ORIG_HEAD",
		"CHERRY_PICK_HEAD",
		"AUTO_MERGE",
		"refs/heads/main",
		"refs/tags/v1.0",
		"sharedindex",
	}
	for _, p := range metaFalse {
		if refpolicy.IsGitDirMetadataPath(p) {
			t.Fatalf("IsGitDirMetadataPath(%q) = true, want false", p)
		}
	}

	// Strict IsPrivateRaw rejects pseudorefs and non-whitelisted one-level root tokens.
	for _, nonStrictPrivate := range []string{"FETCH_HEAD", "MERGE_HEAD", "FOO", "PSEUDO-REF"} {
		if refpolicy.IsPrivateRaw(nonStrictPrivate) {
			t.Fatalf("IsPrivateRaw(%q) = true, want false", nonStrictPrivate)
		}
	}
}
