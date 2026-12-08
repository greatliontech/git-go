package host_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseCeilingDirectoriesCanonicalLiteralAndCancellation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-ceiling-environment",
		"REQ-host-truthful",
	)

	ctx := context.Background()
	sep := string(os.PathListSeparator)

	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _, _ = host.ParseCeilingDirectories(nil, host.Environment{}, "/tmp")
	})

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := host.ParseCeilingDirectories(cancelledCtx, host.Environment{}, "/tmp"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ParseCeilingDirectories(cancelled) = %v, want context.Canceled", err)
	}

	if c, l, err := host.ParseCeilingDirectories(ctx, host.Environment{}, ""); err != nil || len(c) != 0 || len(l) != 0 {
		t.Fatalf("ParseCeilingDirectories(empty) = (%v, %v, %v), want empty", c, l, err)
	}

	root := filepath.FromSlash("/virtual-root")
	symA := filepath.Join(root, "sym-a")
	realA := filepath.Join(root, "real-a")
	missingPath := filepath.Join(root, "missing")
	symLit := filepath.Join(root, "sym-lit")

	var evalCalls []string
	e := host.NewEnvironment(host.EnvironmentOptions{
		EvalSymlinks: func(callCtx context.Context, p string) (string, error) {
			if err := callCtx.Err(); err != nil {
				return "", err
			}
			evalCalls = append(evalCalls, filepath.Clean(p))
			switch filepath.Clean(p) {
			case symA:
				return realA, nil
			case missingPath:
				return "", os.ErrNotExist
			default:
				return filepath.Clean(p), nil
			}
		},
	})

	raw := strings.Join([]string{
		"relative/ignored",
		symA,
		missingPath,
		"", // first empty switches to literal mode
		"", // subsequent empty ignored
		"another/relative",
		symLit + string(filepath.Separator), // trailing separator stripped in literal mode
		symLit + string(filepath.Separator) + ".",                                           // dot segment NOT collapsed in literal mode (skipped)
		symLit + string(filepath.Separator) + "missing" + string(filepath.Separator) + "..", // dot-dot NOT collapsed in literal mode (skipped)
		symLit + string(filepath.Separator) + string(filepath.Separator) + "sub",            // duplicate separator NOT collapsed in literal mode (skipped)
	}, sep)

	canon, lit, err := host.ParseCeilingDirectories(ctx, e, raw)
	if err != nil {
		t.Fatalf("ParseCeilingDirectories: %v", err)
	}
	if !slices.Equal(canon, []string{realA}) {
		t.Fatalf("canonical = %v, want [%s]", canon, realA)
	}
	if !slices.Equal(lit, []string{filepath.Clean(symLit)}) {
		t.Fatalf("literal = %v, want [%s]", lit, filepath.Clean(symLit))
	}
	if slices.Contains(evalCalls, filepath.Clean(symLit)) {
		t.Fatalf("literal ceiling %q must not invoke EvalSymlinks (calls=%v)", symLit, evalCalls)
	}

	// Lstat+Readlink fallback (when EvalSymlinks is nil) also canonicalizes before "" and ignores broken symlinks.
	lstatEnv := host.NewEnvironment(host.EnvironmentOptions{
		Lstat: func(callCtx context.Context, p string) (os.FileInfo, error) {
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			clean := filepath.Clean(p)
			if clean == symA {
				return fakeFileInfo{name: "sym-a", mode: fs.ModeSymlink}, nil
			}
			if clean == missingPath {
				return nil, os.ErrNotExist
			}
			return fakeFileInfo{name: filepath.Base(clean), mode: fs.ModeDir}, nil
		},
		Readlink: func(_ context.Context, p string) (string, error) {
			if filepath.Clean(p) == symA {
				return "real-a", nil
			}
			return "", os.ErrInvalid
		},
	})
	c2, l2, err := host.ParseCeilingDirectories(ctx, lstatEnv, strings.Join([]string{symA, missingPath, "", symLit}, sep))
	if err != nil {
		t.Fatalf("ParseCeilingDirectories(Lstat/Readlink): %v", err)
	}
	if !slices.Equal(c2, []string{realA}) || !slices.Equal(l2, []string{filepath.Clean(symLit)}) {
		t.Fatalf("Lstat/Readlink result = (%v, %v), want ([%s], [%s])", c2, l2, realA, filepath.Clean(symLit))
	}

	// Mid-flight cancellation inside EvalSymlinks propagates immediately.
	midCtx, midCancel := context.WithCancel(ctx)
	cancelEnv := host.NewEnvironment(host.EnvironmentOptions{
		EvalSymlinks: func(callCtx context.Context, _ string) (string, error) {
			midCancel()
			return "", callCtx.Err()
		},
	})
	if _, _, err := host.ParseCeilingDirectories(midCtx, cancelEnv, symA); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-flight cancel = %v, want context.Canceled", err)
	}
}

func TestResolveDiscoveryEnvVariablesAndBooleans(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-path-inputs",
		"REQ-repository-directory-ceiling-environment",
		"REQ-repository-directory-filesystem-stop",
		"REQ-repository-directory-implicit-worktree",
	)

	ctx := context.Background()
	assertPanicsWithPrefix(t, "host:", func() {
		//nolint:staticcheck // Deliberate nil context test.
		_, _ = host.ResolveDiscoveryEnv(nil, host.Environment{})
	})

	// Empty environment leaves all overrides unset and defaults false.
	emptyRes, err := host.ResolveDiscoveryEnv(ctx, host.NewEnvironment(host.EnvironmentOptions{}))
	if err != nil {
		t.Fatalf("ResolveDiscoveryEnv(empty): %v", err)
	}
	if emptyRes.HasGitDir || emptyRes.HasWorktreeDir || emptyRes.HasCommonDir || emptyRes.HasObjectsDir ||
		emptyRes.HasRefBackend || emptyRes.AcrossFilesystem || emptyRes.NoImplicitWorktree ||
		len(emptyRes.CeilingDirs) != 0 || len(emptyRes.LiteralCeilingDirs) != 0 {
		t.Fatalf("ResolveDiscoveryEnv(empty) = %+v, want all zero/false", emptyRes)
	}

	sep := string(os.PathListSeparator)
	ceilA := filepath.FromSlash("/ceil/a")
	ceilB := filepath.FromSlash("/ceil/b")
	populated := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_DIR":                         "/repo/.git",
			"GIT_WORK_TREE":                   "/repo/wt",
			"GIT_COMMON_DIR":                  "/repo/common",
			"GIT_OBJECT_DIRECTORY":            "/repo/objs",
			"GIT_REFERENCE_BACKEND":           "reftable:///repo/refs",
			"GIT_DISCOVERY_ACROSS_FILESYSTEM": "true",
			"GIT_IMPLICIT_WORK_TREE":          "0",
			"GIT_CEILING_DIRECTORIES":         ceilA + sep + sep + ceilB,
		},
	})
	got, err := host.ResolveDiscoveryEnv(ctx, populated)
	if err != nil {
		t.Fatalf("ResolveDiscoveryEnv(populated): %v", err)
	}
	if !got.HasGitDir || got.GitDir != "/repo/.git" ||
		!got.HasWorktreeDir || got.WorktreeDir != "/repo/wt" ||
		!got.HasCommonDir || got.CommonDir != "/repo/common" ||
		!got.HasObjectsDir || got.ObjectsDir != "/repo/objs" ||
		!got.HasRefBackend || got.RefBackend != "reftable:///repo/refs" ||
		!got.AcrossFilesystem || !got.NoImplicitWorktree ||
		!slices.Equal(got.CeilingDirs, []string{filepath.Clean(ceilA)}) ||
		!slices.Equal(got.LiteralCeilingDirs, []string{filepath.Clean(ceilB)}) {
		t.Fatalf("ResolveDiscoveryEnv(populated) = %+v", got)
	}

	// GIT_IMPLICIT_WORK_TREE=true leaves NoImplicitWorktree=false; "" sets NoImplicitWorktree=true.
	impTrue, err := host.ResolveDiscoveryEnv(ctx, host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_IMPLICIT_WORK_TREE": "yes"},
	}))
	if err != nil || impTrue.NoImplicitWorktree {
		t.Fatalf("GIT_IMPLICIT_WORK_TREE=yes -> (%+v, %v), want NoImplicitWorktree=false", impTrue, err)
	}
	impEmpty, err := host.ResolveDiscoveryEnv(ctx, host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{"GIT_IMPLICIT_WORK_TREE": ""},
	}))
	if err != nil || !impEmpty.NoImplicitWorktree {
		t.Fatalf("GIT_IMPLICIT_WORK_TREE=\"\" -> (%+v, %v), want NoImplicitWorktree=true", impEmpty, err)
	}

	// Invalid boolean strings fail with config.ErrInvalidConfig.
	for _, key := range []string{"GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_IMPLICIT_WORK_TREE"} {
		_, bErr := host.ResolveDiscoveryEnv(ctx, host.NewEnvironment(host.EnvironmentOptions{
			Env: map[string]string{key: "not-a-bool"},
		}))
		if !errors.Is(bErr, config.ErrInvalidConfig) {
			t.Fatalf("ResolveDiscoveryEnv(%s=not-a-bool) = %v, want config.ErrInvalidConfig", key, bErr)
		}
	}
}

func TestParseCeilingDirectoriesRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-repository-directory-ceiling-environment")
	ctx := context.Background()
	sep := string(os.PathListSeparator)

	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(1, 8).Draw(rt, "count")
		items := make([]string, 0, count)
		var wantCanon, wantLit []string
		litMode := false

		e := host.NewEnvironment(host.EnvironmentOptions{
			EvalSymlinks: func(_ context.Context, p string) (string, error) {
				if strings.Contains(p, "missing") {
					return "", os.ErrNotExist
				}
				return strings.ReplaceAll(filepath.Clean(p), "alias", "target"), nil
			},
		})

		for i := range count {
			kind := rapid.IntRange(0, 3).Draw(rt, "kind")
			switch kind {
			case 0: // empty separator switch
				items = append(items, "")
				litMode = true
			case 1: // relative
				items = append(items, "rel/sub")
			case 2: // missing absolute
				p := filepath.FromSlash("/root/missing/dir")
				items = append(items, p)
				if litMode {
					wantLit = append(wantLit, filepath.Clean(p))
				}
			case 3: // valid absolute with alias component
				leaf := rapid.SampledFrom([]string{"a", "b", "c"}).Draw(rt, "leaf")
				p := filepath.FromSlash("/root/alias/" + leaf)
				items = append(items, p)
				if litMode {
					wantLit = append(wantLit, filepath.Clean(p))
				} else {
					wantCanon = append(wantCanon, strings.ReplaceAll(filepath.Clean(p), "alias", "target"))
				}
				_ = i
			}
		}

		gotCanon, gotLit, err := host.ParseCeilingDirectories(ctx, e, strings.Join(items, sep))
		if err != nil {
			rt.Fatalf("ParseCeilingDirectories: %v", err)
		}
		if !slices.Equal(gotCanon, wantCanon) {
			rt.Fatalf("canon = %v, want %v (items=%q)", gotCanon, wantCanon, items)
		}
		if !slices.Equal(gotLit, wantLit) {
			rt.Fatalf("lit = %v, want %v (items=%q)", gotLit, wantLit, items)
		}
	})
}
