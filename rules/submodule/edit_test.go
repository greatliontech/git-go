package submodule_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestEditDeclarationsSafetyFirstLosslessAndUndeclared(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-declarations",
	)

	assertPanics(t, func() {
		_, _ = submodule.SetDeclaration(nil, nil, submodule.DeclarationEdit{})
	})
	assertPanics(t, func() {
		_, _ = submodule.SetDeclarationURL(nil, nil, "s", "https://example.com/s.git")
	})
	assertPanics(t, func() {
		_, _ = submodule.SetDeclarationBranch(nil, nil, "s", "main", false)
	})
	assertPanics(t, func() {
		_, _ = submodule.SetDeclarationPath(nil, nil, "s", "s")
	})
	assertPanics(t, func() {
		_, _, _ = submodule.RemoveDeclaration(nil, nil, "s")
	})

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Safety-first: unsafe name, option path, unsafe URL, and existing !command update win BEFORE context.Canceled!
	if _, err := submodule.SetDeclaration(cancelledCtx, nil, submodule.DeclarationEdit{
		Name: "../evil", Path: "s", URL: "https://example.com/s.git",
	}); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclaration(unsafe name, cancelled) = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetDeclaration(cancelledCtx, nil, submodule.DeclarationEdit{
		Name: "s", Path: "-opt", URL: "https://example.com/s.git",
	}); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclaration(option path, cancelled) = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetDeclaration(cancelledCtx, nil, submodule.DeclarationEdit{
		Name: "s", Path: "s", URL: "./%0ahost=evil/s.git",
	}); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclaration(unsafe URL, cancelled) = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetDeclaration(cancelledCtx, nil, submodule.DeclarationEdit{
		Name: "s", Path: "../outside", URL: "https://example.com/s.git",
	}); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("SetDeclaration(outside root, cancelled) = %v, want ErrOutsideRoot", err)
	}
	if _, err := submodule.SetDeclaration(cancelledCtx, nil, submodule.DeclarationEdit{
		Name: "s", Path: "s", URL: "https://example.com/s.git",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("SetDeclaration(safe, cancelled) = %v, want context.Canceled", err)
	}

	unsafeExisting := []byte("[submodule \"s\"]\n\tpath = s\n\turl = https://example.com/s.git\n\tupdate = !run-me\n")
	if _, err := submodule.SetDeclarationURL(cancelledCtx, unsafeExisting, "s", "https://example.com/new.git"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclarationURL on existing !command = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetDeclarationURL(cancelledCtx, nil, "s", "-bad"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclarationURL(-bad, cancelled) = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetDeclarationBranch(cancelledCtx, nil, "../bad", "main", false); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclarationBranch(unsafe name, cancelled) = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetDeclarationPath(cancelledCtx, nil, "s", "-bad"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclarationPath(-bad, cancelled) = %v, want ErrUnsafeDeclaration", err)
	}
	if _, _, err := submodule.RemoveDeclaration(cancelledCtx, nil, "../bad"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("RemoveDeclaration(unsafe name, cancelled) = %v, want ErrUnsafeDeclaration", err)
	}
	if _, _, err := submodule.RemoveDeclaration(cancelledCtx, unsafeExisting, "s"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("RemoveDeclaration(existing !command, cancelled) = %v, want ErrUnsafeDeclaration ahead of cancellation", err)
	}
	if _, _, err := submodule.RemoveDeclaration(context.Background(), unsafeExisting, "s"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("RemoveDeclaration(existing !command) = %v, want ErrUnsafeDeclaration", err)
	}

	// Regression: non-safety conversion errors (shallow = not-a-bool, update = bogus, or in another section)
	// MUST NEVER disable existing-section safety checks!
	unsafeWithBadBool := []byte("[submodule \"other\"]\n\tshallow = not-a-bool\n[submodule \"s\"]\n\tpath = -evil\n\turl = https://example.com/s.git\n\tshallow = also-bad\n")
	if _, err := submodule.SetDeclarationURL(cancelledCtx, unsafeWithBadBool, "s", "https://example.com/new.git"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclarationURL with bad bool = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetDeclarationBranch(cancelledCtx, unsafeWithBadBool, "s", "main", false); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclarationBranch with bad bool = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetDeclarationPath(cancelledCtx, unsafeWithBadBool, "s", "safe/path"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclarationPath with existing -evil path = %v, want ErrUnsafeDeclaration", err)
	}
	if _, err := submodule.SetDeclaration(cancelledCtx, unsafeWithBadBool, submodule.DeclarationEdit{
		Name: "s", Path: "safe/path", URL: "https://example.com/new.git",
	}); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("SetDeclaration with existing -evil path = %v, want ErrUnsafeDeclaration", err)
	}
	if _, _, err := submodule.RemoveDeclaration(cancelledCtx, unsafeWithBadBool, "s"); !errors.Is(err, submodule.ErrUnsafeDeclaration) {
		t.Fatalf("RemoveDeclaration with bad bool and -evil path = %v, want ErrUnsafeDeclaration", err)
	}

	// End-to-end lossless editing preserving comments and unrelated sections.
	ctx := context.Background()
	initial := []byte("# Top header comment\n[other]\n\tkeep = 1 ; inline comment\n")

	withAlpha, err := submodule.SetDeclaration(ctx, initial, submodule.DeclarationEdit{
		Name:   "alpha",
		Path:   "deps/alpha",
		URL:    "../alpha.git",
		Branch: "release",
	})
	if err != nil {
		t.Fatalf("SetDeclaration(alpha): %v", err)
	}
	withBoth, err := submodule.SetDeclaration(ctx, withAlpha, submodule.DeclarationEdit{
		Name: "beta",
		Path: "deps/beta",
		URL:  "https://example.com/beta.git",
	})
	if err != nil {
		t.Fatalf("SetDeclaration(beta): %v", err)
	}

	updated, err := submodule.SetDeclarationURL(ctx, withBoth, "alpha", "../alpha-v2.git")
	if err != nil {
		t.Fatalf("SetDeclarationURL: %v", err)
	}
	updated, err = submodule.SetDeclarationBranch(ctx, updated, "alpha", ".", false)
	if err != nil {
		t.Fatalf("SetDeclarationBranch(.): %v", err)
	}
	updated, err = submodule.SetDeclarationPath(ctx, updated, "beta", "vendor/beta")
	if err != nil {
		t.Fatalf("SetDeclarationPath: %v", err)
	}

	parsed, err := submodule.ParseDeclarations(updated, submodule.DefaultParseOptions())
	if err != nil {
		t.Fatalf("ParseDeclarations(updated): %v", err)
	}
	aDecl, _ := parsed.ByName("alpha")
	bDecl, _ := parsed.ByName("beta")
	if aDecl.Path != "deps/alpha" || aDecl.URL != "../alpha-v2.git" || aDecl.Branch != "." {
		t.Fatalf("alpha after edits = %+v", aDecl)
	}
	if bDecl.Path != "vendor/beta" || bDecl.URL != "https://example.com/beta.git" || bDecl.HasBranch {
		t.Fatalf("beta after edits = %+v", bDecl)
	}

	// SetDeclarationBranch with setDefault=true removes branch key, and succeeds idempotently when already absent.
	updated, err = submodule.SetDeclarationBranch(ctx, updated, "alpha", "", true)
	if err != nil {
		t.Fatalf("SetDeclarationBranch(default): %v", err)
	}
	updated, err = submodule.SetDeclarationBranch(ctx, updated, "alpha", "", true)
	if err != nil {
		t.Fatalf("SetDeclarationBranch(default idempotent): %v", err)
	}
	parsedAfterUnset, err := submodule.ParseDeclarations(updated, submodule.DefaultParseOptions())
	if err != nil {
		t.Fatal(err)
	}
	if aAfter, _ := parsedAfterUnset.ByName("alpha"); aAfter.HasBranch {
		t.Fatalf("alpha branch still set after setDefault: %+v", aAfter)
	}

	// Contradictory SetDeclarationBranch inputs fail with ErrLifecycleRefused.
	if _, err := submodule.SetDeclarationBranch(ctx, updated, "alpha", "main", true); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("SetDeclarationBranch(branch+default) = %v, want ErrLifecycleRefused", err)
	}
	if _, err := submodule.SetDeclarationBranch(ctx, updated, "alpha", "", false); !errors.Is(err, submodule.ErrLifecycleRefused) {
		t.Fatalf("SetDeclarationBranch(neither) = %v, want ErrLifecycleRefused", err)
	}

	// Undeclared submodule fails SetDeclarationURL, SetDeclarationBranch, and SetDeclarationPath with ErrUndeclared.
	if _, err := submodule.SetDeclarationURL(ctx, updated, "missing", "https://example.com/m.git"); !errors.Is(err, submodule.ErrUndeclared) {
		t.Fatalf("SetDeclarationURL(missing) = %v, want ErrUndeclared", err)
	}
	if _, err := submodule.SetDeclarationBranch(ctx, updated, "missing", "main", false); !errors.Is(err, submodule.ErrUndeclared) {
		t.Fatalf("SetDeclarationBranch(missing) = %v, want ErrUndeclared", err)
	}
	if _, err := submodule.SetDeclarationPath(ctx, updated, "missing", "deps/m"); !errors.Is(err, submodule.ErrUndeclared) {
		t.Fatalf("SetDeclarationPath(missing) = %v, want ErrUndeclared", err)
	}

	// RemoveDeclaration returns (unchanged, false, nil) when absent and (edited, true, nil) when removed,
	// preserving leading comments and unrelated sections!
	unchanged, removed, err := submodule.RemoveDeclaration(ctx, updated, "missing")
	if err != nil || removed || string(unchanged) != string(updated) {
		t.Fatalf("RemoveDeclaration(missing) = (%v, %v)", removed, err)
	}
	afterRemoveAlpha, removed, err := submodule.RemoveDeclaration(ctx, updated, "alpha")
	if err != nil || !removed {
		t.Fatalf("RemoveDeclaration(alpha) = (%v, %v)", removed, err)
	}
	afterRemoveBoth, removed, err := submodule.RemoveDeclaration(ctx, afterRemoveAlpha, "beta")
	if err != nil || !removed {
		t.Fatalf("RemoveDeclaration(beta) = (%v, %v)", removed, err)
	}
	if !strings.Contains(string(afterRemoveBoth), "# Top header comment\n[other]\n\tkeep = 1 ; inline comment\n") {
		t.Fatalf("unrelated comments/sections lost after round-trip: %q", string(afterRemoveBoth))
	}
}

func TestRapidLosslessDeclarationRoundTrip(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		ctx := context.Background()
		comment := rapid.SampledFrom([]string{
			"# preserved top comment\n",
			"; semicolon header\n\n",
		}).Draw(t, "comment")
		keepBlock := "[submodule \"keep\"]\n\t# keep comment\n\tpath = deps/keep\n\turl = https://example.com/keep.git\n"
		base := []byte(comment + keepBlock)

		subName := rapid.SampledFrom([]string{"temp", "nested/mod", "mod_1"}).Draw(t, "subName")
		subPath := rapid.SampledFrom([]string{"a", "a/b", "vendor/x"}).Draw(t, "subPath")
		branch := rapid.SampledFrom([]string{"", "main", "."}).Draw(t, "branch")

		edited, err := submodule.SetDeclaration(ctx, base, submodule.DeclarationEdit{
			Name:   subName,
			Path:   subPath,
			URL:    "../repo.git",
			Branch: branch,
		})
		if err != nil {
			t.Fatalf("SetDeclaration: %v", err)
		}
		edited, err = submodule.SetDeclarationURL(ctx, edited, subName, "https://example.com/updated.git")
		if err != nil {
			t.Fatalf("SetDeclarationURL: %v", err)
		}
		restored, removed, err := submodule.RemoveDeclaration(ctx, edited, subName)
		if err != nil || !removed {
			t.Fatalf("RemoveDeclaration = (%v, %v)", removed, err)
		}
		if !strings.HasPrefix(string(restored), comment+keepBlock) {
			t.Fatalf("lossless prefix mismatch:\ngot:  %q\nwant prefix: %q", string(restored), comment+keepBlock)
		}
	})
}
