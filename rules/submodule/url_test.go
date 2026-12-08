package submodule_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/rules/submodule"
	"pgregory.net/rapid"
)

func TestIsRelativeAndResolveRelativeURL(t *testing.T) {
	t.Parallel()

	for _, u := range []string{"./sub", "../sub", "./", "../"} {
		if !submodule.IsRelativeURL(u) {
			t.Fatalf("IsRelativeURL(%q) = false, want true", u)
		}
	}
	for _, u := range []string{"", "sub", "/abs", `.\win`, "https://example.com/a.git"} {
		if submodule.IsRelativeURL(u) {
			t.Fatalf("IsRelativeURL(%q) = true, want false", u)
		}
	}

	if _, err := submodule.ResolveRelativeURL("", "../sub", ""); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("empty baseURL = %v, want ErrLifecycleRefused", err)
	}

	cases := []struct {
		baseURL string
		relURL  string
		upPath  string
		want    string
	}{
		// Non-local and absolute URLs pass through unchanged even with empty baseURL.
		{"", "https://example.com/sub.git", "../", "https://example.com/sub.git"},
		{"", "git@example.com:org/sub.git", "../", "git@example.com:org/sub.git"},
		{"", "/abs/path/sub.git", "../", "/abs/path/sub.git"},
		// HTTP/SSH/file/helper URLs.
		{"https://example.com/org/super.git", "../sub.git", "../../", "https://example.com/org/sub.git"},
		{"https://example.com/org/super.git/", "./sub.git", "", "https://example.com/org/super.git/sub.git"},
		{"ssh://hostname/repo", "../subrepo", "", "ssh://hostname/subrepo"},
		{"ssh://hostname:22/repo", "../subrepo", "", "ssh://hostname:22/subrepo"},
		{"file:///tmp/repo", "../subrepo", "", "file:///tmp/subrepo"},
		{"helper:://hostname/repo", "../subrepo", "", "helper:://hostname/subrepo"},
		// Absolute local paths (including root "/" and double-slash prefix).
		{"/", "./sub.git", "../", "/sub.git"},
		{"/", "../sub.git", "../", "sub.git"},
		{"/srv/git/super.git", "../sub.git", "../../", "/srv/git/sub.git"},
		{"/repo.git", "../sub.git", "../../", "/sub.git"},
		{"//somewhere else/repo", "../subrepo", "", "//somewhere else/subrepo"},
		{"//somewhere else/repo", "../../subrepo", "", "//subrepo"},
		{"//somewhere else/repo", "../../../subrepo", "", "/subrepo"},
		{"//somewhere else/repo", "../../../../subrepo", "", "subrepo"},
		// SCP-like host:path URLs and colon separator preservation.
		{"user@host:repo", "../subrepo", "", "user@host:subrepo"},
		{"user@host:dir/repo.git", "../sub.git", "", "user@host:dir/sub.git"},
		{"user@host:dir/repo.git", "../../sub.git", "", "user@host:sub.git"},
		{"user@host:path/to/repo", "../subrepo", "", "user@host:path/to/subrepo"},
		{"user@host:/", "./sub.git", "", "user@host:/sub.git"},
		{"user@host:/", "../sub.git", "", "user@host:sub.git"},
		{"user@host:/repo", "../sub.git", "", "user@host:/sub.git"},
		{"user@host:/repo", "../../sub.git", "", "user@host:sub.git"},
		// Relative local base paths without and with upPath.
		{"foo", "../subrepo", "", "subrepo"},
		{"foo", "../subrepo", "../", "../subrepo"},
		{"foo/bar", "../subrepo", "", "foo/subrepo"},
		{"./foo", "../subrepo", "", "subrepo"},
		{"./foo/bar", "../subrepo", "", "foo/subrepo"},
		{"../foo", "../subrepo", "", "../subrepo"},
		{"../foo", "../subrepo", "../../", "../../../subrepo"},
		{"../foo/bar", "../subrepo", "", "../foo/subrepo"},
		{"../foo/bar.git", "../bar/a/b/c", "", "../foo/bar/a/b/c"},
		{"../foo/bar.git", "../bar/a/b/c", "../../../", "../../../../foo/bar/a/b/c"},
		// Trailing slash preservation/trimming.
		{"https://example.com/org/repo", "./", "", "https://example.com/org/repo/"},
		{"https://example.com/org/repo", "./sub/", "", "https://example.com/org/repo/sub"},
	}

	for _, tc := range cases {
		got, err := submodule.ResolveRelativeURL(tc.baseURL, tc.relURL, tc.upPath)
		if err != nil || got != tc.want {
			t.Fatalf("ResolveRelativeURL(%q, %q, %q) = (%q, %v), want (%q, nil)",
				tc.baseURL, tc.relURL, tc.upPath, got, err, tc.want)
		}
	}

	// Excess "../" past root is refused with ErrLifecycleRefused.
	for _, bad := range []struct {
		base string
		rel  string
	}{
		{"../foo", "../../sub"},
		{"foo", "../../sub"},
		{"user@host:repo", "../../../sub"},
		{"user@host:/", "../../sub"},
		{"/", "../../sub"},
		{"/repo", "../../../sub"},
		{"//somewhere else/repo", "../../../../../subrepo"},
	} {
		if _, err := submodule.ResolveRelativeURL(bad.base, bad.rel, "../"); !errors.Is(err, submodule.ErrLifecycleRefused) {
			t.Fatalf("ResolveRelativeURL(%q, %q) = %v, want ErrLifecycleRefused", bad.base, bad.rel, err)
		}
	}
}

func TestUpPathAndDefaultPathFromURL(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		subPath string
		want    string
	}{
		{"sub", "../"},
		{"a/b", "../../"},
		{"a/b/c", "../../../"},
	} {
		got, err := submodule.UpPath(tc.subPath)
		if err != nil || got != tc.want {
			t.Fatalf("UpPath(%q) = (%q, %v), want (%q, nil)", tc.subPath, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "/abs", "../escape", "a//b", "a/./b", "sub/"} {
		if _, err := submodule.UpPath(bad); !errors.Is(err, submodule.ErrLifecycleRefused) {
			t.Fatalf("UpPath(%q) = %v, want ErrLifecycleRefused", bad, err)
		}
	}

	urlCases := []struct {
		rawURL string
		want   string
	}{
		{"https://example.com/org/foo.git", "foo"},
		{"https://example.com/org/foo.git/", "foo"},
		{"https://example.com/org/foo/.git/", "foo"},
		{"https://example.com/.git", "example.com"},
		{"ssh://user@example.com:2222/.git/", "example.com"},
		{"git@github.com:org/bar.git", "bar"},
		{"git@github.com:.git", "github.com"},
		{"git@github.com:Foo::Bar.git", "Foo::Bar"},
		{"git@github.com:org::sub/.git", "org::sub"},
		{"foo:bar.git", "bar"},
		{"helper::user@host:repo.git", "repo"},
		{"helper::https://example.com/org/repo.git", "repo"},
		{"helper:://hostname/repo.git", "repo"},
		{"ssh://user@example.com:2222", "example.com"},
		{"ssh://[::1]", "::1"},
		{"ssh://[::1]:2222", "::1"},
		{"/foo/bar:2222.git", "bar:2222"},
		{"./local/repo/", "repo"},
		{"https://example.com/my\trepo\nname.git", "my repo name"},
	}
	for _, tc := range urlCases {
		got, err := submodule.DefaultPathFromURL(tc.rawURL)
		if err != nil || got != tc.want {
			t.Fatalf("DefaultPathFromURL(%q) = (%q, %v), want (%q, nil)", tc.rawURL, got, err, tc.want)
		}
	}

	for _, badURL := range []string{
		"",
		"/",
		".git",
		"/.git",
		"file:///.git",
		"https://",
		"https:///",
		"helper::",
		"https://example.com/.",
		"https://example.com/..",
		"https://example.com/   .git",
		"https://example.com/foo\x00bar.git",
	} {
		if _, err := submodule.DefaultPathFromURL(badURL); !errors.Is(err, submodule.ErrLifecycleRefused) {
			t.Fatalf("DefaultPathFromURL(%q) = %v, want ErrLifecycleRefused", badURL, err)
		}
	}
}

func TestRapidUpPathAndRelativeURL(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		segs := rapid.SliceOfN(rapid.SampledFrom([]string{"a", "sub", "dir1", "x_y"}), 1, 6).Draw(t, "segs")
		subPath := strings.Join(segs, "/")
		up, err := submodule.UpPath(subPath)
		if err != nil {
			t.Fatalf("UpPath(%q): %v", subPath, err)
		}
		if strings.Count(up, "../") != len(segs) || len(up) != 3*len(segs) {
			t.Fatalf("UpPath(%q) = %q, want %d '../' segments", subPath, up, len(segs))
		}

		leaf := rapid.SampledFrom([]string{"child", "nested/child"}).Draw(t, "leaf")
		got, err := submodule.ResolveRelativeURL("../upstream/super.git", "../"+leaf+".git", up)
		if err != nil {
			t.Fatalf("ResolveRelativeURL failed: %v", err)
		}
		want := up + "../upstream/" + leaf + ".git"
		if got != want {
			t.Fatalf("ResolveRelativeURL = %q, want %q", got, want)
		}
	})
}

func TestResolveRelativeURLWindowsDrivePaths(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		remote string
		rel    string
		want   string
	}{
		{`C:\Users\name\super`, "../child.git", "C:/Users/name/child.git"},
		{`C:/Users/name/super/`, "../child.git", "C:/Users/name/child.git"},
		{`C:/repo`, "../child.git", "C:/child.git"},
		{`c:\a\b`, "./sub", "c:/a/b/sub"},
		{`C:\a\b`, "../", "C:/a"},
		{`C:\a`, "../", "C:/"},
		{`D:\work\org\super.git`, "../../other/sub.git", "D:/work/other/sub.git"},
	} {
		got, err := submodule.ResolveRelativeURL(tc.remote, tc.rel, "")
		if err != nil {
			t.Fatalf("ResolveRelativeURL(%q, %q): %v", tc.remote, tc.rel, err)
		}
		if got != tc.want {
			t.Fatalf("ResolveRelativeURL(%q, %q) = %q, want %q", tc.remote, tc.rel, got, tc.want)
		}
	}

	for _, tc := range []struct {
		remote string
		rel    string
	}{
		{`C:/`, "../child.git"},
		{`C:\`, "../child.git"},
		{`C:/repo`, "../../escape.git"},
	} {
		if got, err := submodule.ResolveRelativeURL(tc.remote, tc.rel, ""); !errors.Is(err, submodule.ErrLifecycleRefused) {
			t.Fatalf("ResolveRelativeURL(%q, %q) = (%q, %v), want ErrLifecycleRefused", tc.remote, tc.rel, got, err)
		}
	}
}
