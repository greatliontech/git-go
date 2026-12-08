package submodule_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

func TestCheckNamePathAndURLSafety(t *testing.T) {
	t.Parallel()

	badNames := []struct {
		name  string
		cause submodule.UnsafeCause
	}{
		{"", submodule.UnsafeEmptyName},
		{"..", submodule.UnsafeDotDotName},
		{"../foo", submodule.UnsafeDotDotName},
		{"/../foo", submodule.UnsafeDotDotName},
		{`..\foo`, submodule.UnsafeDotDotName},
		{`\..\foo`, submodule.UnsafeDotDotName},
		{"foo/..", submodule.UnsafeDotDotName},
		{"foo/../", submodule.UnsafeDotDotName},
		{`foo\..`, submodule.UnsafeDotDotName},
		{`foo\..\`, submodule.UnsafeDotDotName},
		{"foo/../bar", submodule.UnsafeDotDotName},
		{`foo\../bar`, submodule.UnsafeDotDotName},
	}
	for _, tc := range badNames {
		if got, ok := submodule.CheckName(tc.name); ok || got != tc.cause {
			t.Fatalf("CheckName(%q) = (%v, %v), want (%v, false)", tc.name, got, ok, tc.cause)
		}
	}

	goodNames := []string{
		"a",
		".",
		"...",
		"a..b",
		"..foo",
		"foo..",
		"valid/with/paths",
		`valid\with\backslashes`,
		"-leading-dash-name-is-only-path-restricted",
	}
	for _, name := range goodNames {
		if got, ok := submodule.CheckName(name); !ok || got != 0 {
			t.Fatalf("CheckName(%q) = (%v, %v), want (0, true)", name, got, ok)
		}
	}

	if got, ok := submodule.CheckPath("-option"); ok || got != submodule.UnsafeOptionPath {
		t.Fatalf("CheckPath(-option) = (%v, %v), want (UnsafeOptionPath, false)", got, ok)
	}
	for _, p := range []string{"", "sub", "a/-b/c", "./sub"} {
		if got, ok := submodule.CheckPath(p); !ok || got != 0 {
			t.Fatalf("CheckPath(%q) = (%v, %v), want (0, true)", p, got, ok)
		}
	}

	badURLs := []struct {
		url   string
		cause submodule.UnsafeCause
	}{
		{"-a./foo", submodule.UnsafeOptionURL},
		{"--upload-pack=evil", submodule.UnsafeOptionURL},
		{"./%0ahost=example.com/foo.git", submodule.UnsafeURLNewline},
		{"./%0ahost=evil.example.com:8080/repo.git", submodule.UnsafeURLNewline},
		{`.\foo%0Abar:8080/repo.git`, submodule.UnsafeURLNewline},
		{`.\foo%0Abar`, submodule.UnsafeURLNewline},
		{"../foo\nbar", submodule.UnsafeURLNewline},
		{"git://example.com/repo%0ahost=evil", submodule.UnsafeURLNewline},
		{"../../..//test/foo.git", submodule.UnsafeURLDotDotTarget},
		{"../../../../../:localhost:8080/foo.git", submodule.UnsafeURLDotDotTarget},
		{`..\../.\../:example.com/foo.git`, submodule.UnsafeURLDotDotTarget},
		{`..\../.\..//example.com/foo.git`, submodule.UnsafeURLDotDotTarget},
		{"https://one.example.com/evil?%0ahost=two.example.com", submodule.UnsafeURLNewline},
		{"http::https://one.example.com/evil?%0Ahost=two.example.com", submodule.UnsafeURLNewline},
		{"https:///example.com/foo.git", submodule.UnsafeUnnormalizableURL},
		{"http://example.com:test/foo.git", submodule.UnsafeUnnormalizableURL},
		{"https::example.com/foo.git", submodule.UnsafeUnnormalizableURL},
		{"http:::example.com/foo.git", submodule.UnsafeUnnormalizableURL},
		{"ftps://:443/foo.git", submodule.UnsafeUnnormalizableURL},
	}
	for _, tc := range badURLs {
		if got, ok := submodule.CheckURL(tc.url); ok || got != tc.cause {
			t.Fatalf("CheckURL(%q) = (%v, %v), want (%v, false)", tc.url, got, ok, tc.cause)
		}
	}

	goodURLs := []string{
		"./bar/baz/foo.git",
		"../../bar/baz/foo.git",
		`..\..\bar\baz\foo.git`,
		"./:colon-without-dotdot/foo.git",
		".//double-slash-without-dotdot/foo.git",
		"./%00not-newline/foo.git",
		"./plus+is+literal/foo.git",
		"https://example.com/foo.git",
		"http://example.com:8080/foo.git",
		"https::https://example.com/foo.git",
		"git://example.com/foo.git",
		"git@example.com:org/repo.git",
		"ssh://git@example.com/org/repo.git",
		"file:///tmp/repo.git",
	}
	for _, u := range goodURLs {
		if got, ok := submodule.CheckURL(u); !ok || got != 0 {
			t.Fatalf("CheckURL(%q) = (%v, %v), want (0, true)", u, got, ok)
		}
	}

	// ValidateDeclaration checks Name -> Path -> URL -> UpdateCommand in deterministic order.
	cmdDecl := submodule.Declaration{
		Name:      "sub",
		Path:      "sub",
		HasPath:   true,
		URL:       "https://example.com/sub.git",
		HasURL:    true,
		Update:    submodule.UpdateStrategy{Kind: submodule.UpdateCommand, Command: "echo pwned"},
		HasUpdate: true,
	}
	if uErr := submodule.ValidateDeclaration(cmdDecl); uErr == nil || uErr.Cause != submodule.UnsafeCommandUpdate {
		t.Fatalf("ValidateDeclaration(!command) = %+v, want UnsafeCommandUpdate", uErr)
	}
	safeDecl := cmdDecl
	safeDecl.Update = submodule.UpdateStrategy{Kind: submodule.UpdateCheckout}
	if uErr := submodule.ValidateDeclaration(safeDecl); uErr != nil {
		t.Fatalf("ValidateDeclaration(safe) = %v, want nil", uErr)
	}
}

func TestValidateWorkspacePathSafetyFirstAndSymlinks(t *testing.T) {
	t.Parallel()

	ws := mustNewTreeWorkspace(t, object.SHA1)
	mustMkdirWS(t, ws, "real/dir")
	mustSymlinkWS(t, ws, "symleaf", "real/dir")
	mustSymlinkWS(t, ws, "a/symanc", "../real")

	assertPanics(t, func() {
		_ = submodule.ValidateWorkspacePath(nil, ws, "sub", "sub")
	})
	assertPanics(t, func() {
		_ = submodule.ValidateWorkspacePath(context.Background(), nil, "sub", "sub")
	})

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Safety-first: unsafe name and option-like path win BEFORE cancellation or workspace I/O.
	spy := newSpyWorkspace(ws)
	err := submodule.ValidateWorkspacePath(cancelledCtx, spy, "../bad", "ok/path")
	var uErr *submodule.UnsafeDeclarationError
	if !errors.As(err, &uErr) || uErr.Cause != submodule.UnsafeDotDotName {
		t.Fatalf("unsafe name with cancelled ctx = %v, want UnsafeDotDotName", err)
	}
	err = submodule.ValidateWorkspacePath(cancelledCtx, spy, "ok", "-option-path")
	if !errors.As(err, &uErr) || uErr.Cause != submodule.UnsafeOptionPath {
		t.Fatalf("option path with cancelled ctx = %v, want UnsafeOptionPath", err)
	}
	// Outside-root path validation also runs ahead of cancellation and I/O.
	err = submodule.ValidateWorkspacePath(cancelledCtx, spy, "ok", "../escape")
	if !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("outside-root path with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	// Safe, confined path with cancelled context returns context.Canceled without touching workspace.
	err = submodule.ValidateWorkspacePath(cancelledCtx, spy, "ok", "real/dir/newsub")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx = %v, want context.Canceled", err)
	}
	if len(spy.lstatedPaths()) != 0 {
		t.Fatalf("unexpected Lstat calls on pre-I/O failures: %v", spy.lstatedPaths())
	}

	ctx := context.Background()
	// Leaf symlink rejected as UnsafeSymlinkPath.
	err = submodule.ValidateWorkspacePath(ctx, spy, "sub", "symleaf")
	if !errors.As(err, &uErr) || uErr.Cause != submodule.UnsafeSymlinkPath || uErr.Path != "symleaf" {
		t.Fatalf("leaf symlink = %v (%+v), want UnsafeSymlinkPath", err, uErr)
	}
	// Ancestor symlink rejected as UnsafeSymlinkPath before descending beneath it.
	err = submodule.ValidateWorkspacePath(ctx, spy, "sub", "a/symanc/child/grand")
	if !errors.As(err, &uErr) || uErr.Cause != submodule.UnsafeSymlinkPath || uErr.Path != "a/symanc/child/grand" {
		t.Fatalf("ancestor symlink = %v (%+v), want UnsafeSymlinkPath", err, uErr)
	}
	// Missing intermediate and leaf components are allowed.
	if err := submodule.ValidateWorkspacePath(ctx, spy, "sub", "real/dir/missing/child"); err != nil {
		t.Fatalf("missing path components = %v, want nil", err)
	}
	if err := submodule.ValidateWorkspacePath(ctx, spy, "", "real/dir"); err != nil {
		t.Fatalf("existing directory path = %v, want nil", err)
	}
}

func TestRapidNameAndURLSafetyInvariants(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		segs := rapid.SliceOfN(
			rapid.SampledFrom([]string{"a", "sub", ".", "..", "...", "..a", "a..", "-x", "foo_1"}),
			1, 5,
		).Draw(t, "segs")
		seps := rapid.SliceOfN(rapid.SampledFrom([]string{"/", `\`, "/"}), len(segs)-1, len(segs)-1).Draw(t, "seps")

		var b strings.Builder
		hasDotDot := false
		for i, seg := range segs {
			if seg == ".." {
				hasDotDot = true
			}
			b.WriteString(seg)
			if i < len(seps) {
				b.WriteString(seps[i])
			}
		}
		name := b.String()
		cause, ok := submodule.CheckName(name)
		if hasDotDot {
			if ok || cause != submodule.UnsafeDotDotName {
				t.Fatalf("CheckName(%q) = (%v, %v), want (UnsafeDotDotName, false)", name, cause, ok)
			}
		} else if !ok || cause != 0 {
			t.Fatalf("CheckName(%q) = (%v, %v), want (0, true)", name, cause, ok)
		}
	})

	rapid.Check(t, func(t *rapid.T) {
		dotDots := rapid.IntRange(1, 5).Draw(t, "dotDots")
		sep := rapid.SampledFrom([]string{"../", `..\`}).Draw(t, "sep")
		target := rapid.SampledFrom([]string{":localhost/r.git", "/abs/r.git", "safe/r.git"}).Draw(t, "target")
		u := strings.Repeat(sep, dotDots) + target
		cause, ok := submodule.CheckURL(u)
		wantUnsafe := strings.HasPrefix(target, ":") || strings.HasPrefix(target, "/")
		if wantUnsafe && (ok || cause != submodule.UnsafeURLDotDotTarget) {
			t.Fatalf("CheckURL(%q) = (%v, %v), want (UnsafeURLDotDotTarget, false)", u, cause, ok)
		}
		if !wantUnsafe && (!ok || cause != 0) {
			t.Fatalf("CheckURL(%q) = (%v, %v), want (0, true)", u, cause, ok)
		}
	})
}
