package repo_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/config/settings"
)

func mustParseRefConfigView(t *testing.T, raw string) *config.View {
	t.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{Scope: config.ScopeLocal, Name: "test"})
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	v, err := config.NewView(src)
	if err != nil {
		t.Fatalf("NewView: %v", err)
	}
	return &v
}

func TestTranslateBranchAndSortConfig(t *testing.T) {
	t.Parallel()

	def, err := repo.TranslateBranchAndSortConfig(nil)
	if err != nil {
		t.Fatalf("TranslateBranchAndSortConfig(nil): %v", err)
	}
	if def.AutoSetupMerge != settings.AutoMergeTrue || def.AutoSetupRebase != settings.AutoRebaseNever {
		t.Fatalf("unexpected nil defaults: %+v", def)
	}

	view := mustParseRefConfigView(t, `
[branch]
	autoSetupMerge = inherit
	autoSetupRebase = remote
	sort = refname
	sort = -committerdate
[tag]
	sort = -version:refname
[versionsort]
	prereleaseSuffix = -alpha
	suffix = -rc
	suffix = -beta
[branch "main"]
	deleteMerged = false
[branch "topic"]
	deleteMerged = false
	deleteMerged = true
`)
	got, err := repo.TranslateBranchAndSortConfig(view)
	if err != nil {
		t.Fatalf("TranslateBranchAndSortConfig: %v", err)
	}
	if got.AutoSetupMerge != settings.AutoMergeInherit || got.AutoSetupRebase != settings.AutoRebaseRemote {
		t.Fatalf("unexpected tracking modes: %+v", got)
	}
	if !got.AutoSetupRebase.ShouldSetupRebase(true) || got.AutoSetupRebase.ShouldSetupRebase(false) {
		t.Fatalf("ShouldSetupRebase(remote) mismatch")
	}
	wantBranchSort := []settings.SortKey{
		{Field: settings.SortFieldCommitterDate, Descending: true},
		{Field: settings.SortFieldRefName, Descending: false},
	}
	wantTagSort := []settings.SortKey{
		{Field: settings.SortFieldVersionRefName, Descending: true},
	}
	if !slices.Equal(got.BranchSort, wantBranchSort) || !slices.Equal(got.TagSort, wantTagSort) {
		t.Fatalf("unexpected sort keys: branch=%+v tag=%+v", got.BranchSort, got.TagSort)
	}
	if !got.IgnoredDeprecatedPrerelease || !slices.Equal(got.VersionSortSuffixes, []string{"-rc", "-beta"}) {
		t.Fatalf("unexpected versionsort suffixes: %+v", got)
	}
	if !got.DeleteMergedOptOut["main"] || got.DeleteMergedOptOut["topic"] {
		t.Fatalf("unexpected DeleteMergedOptOut: %v", got.DeleteMergedOptOut)
	}

	// Empty sort entry resets accumulated sort keys.
	resetView := mustParseRefConfigView(t, "[branch]\n\tsort = -committerdate\n\tsort =\n")
	resetGot, err := repo.TranslateBranchAndSortConfig(resetView)
	if err != nil || len(resetGot.BranchSort) != 0 {
		t.Fatalf("empty sort reset = (%+v, %v)", resetGot, err)
	}

	// Fallback to prereleaseSuffix when suffix is absent.
	oldView := mustParseRefConfigView(t, "[versionsort]\n\tprereleaseSuffix = -pre\n")
	oldGot, err := repo.TranslateBranchAndSortConfig(oldView)
	if err != nil || oldGot.IgnoredDeprecatedPrerelease || !slices.Equal(oldGot.VersionSortSuffixes, []string{"-pre"}) {
		t.Fatalf("prereleaseSuffix fallback = (%+v, %v)", oldGot, err)
	}

	// Invalid values (including invalid sort tokens) fail with config.ErrInvalidConfig (*config.ConversionError).
	for _, raw := range []string{
		"[branch]\n\tautoSetupMerge = bogus\n",
		"[branch]\n\tautoSetupMerge = default\n",
		"[branch]\n\tautoSetupRebase = bogus\n",
		"[branch]\n\tautoSetupRebase = default\n",
		"[branch]\n\tsort = bogus-field\n",
		"[branch]\n\tsort\n",
		"[tag]\n\tsort = bogus-tag-field\n",
		"[tag]\n\tsort\n",
		"[branch \"x\"]\n\tdeleteMerged = maybe\n",
	} {
		badV := mustParseRefConfigView(t, raw)
		_, err := repo.TranslateBranchAndSortConfig(badV)
		var convErr *config.ConversionError
		if !errors.Is(err, config.ErrInvalidConfig) || !errors.As(err, &convErr) {
			t.Fatalf("expected ErrInvalidConfig (*ConversionError) for %q, got %v", raw, err)
		}
	}
}
