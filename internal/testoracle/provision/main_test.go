package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestProvisionCLIDispatchFlagsAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("default_build_quiet", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		gotRoot := ""
		code := run(context.Background(), nil, &out, &errBuf, provisionRunner{
			repoRoot: func() (string, error) { return "/repo", nil },
			provisionSource: func(context.Context, string) (string, error) {
				t.Fatal("unexpected provisionSource call")
				return "", nil
			},
			provisionGit: func(_ context.Context, root string) (string, error) {
				gotRoot = root
				return "/repo/.ref/git-oracle/gen/bin/git", nil
			},
		})
		if code != 0 || gotRoot != "/repo" || out.Len() != 0 || errBuf.Len() != 0 {
			t.Fatalf("run() = %d, root=%q, stdout=%q, stderr=%q", code, gotRoot, out.String(), errBuf.String())
		}
	})

	t.Run("default_build_print_path", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		code := run(context.Background(), []string{"-print-path"}, &out, &errBuf, provisionRunner{
			repoRoot: func() (string, error) { return "/repo", nil },
			provisionSource: func(context.Context, string) (string, error) {
				t.Fatal("unexpected provisionSource call")
				return "", nil
			},
			provisionGit: func(context.Context, string) (string, error) {
				return "/repo/.ref/git-oracle/gen/bin/git", nil
			},
		})
		if code != 0 || out.String() != "/repo/.ref/git-oracle/gen/bin/git\n" || errBuf.Len() != 0 {
			t.Fatalf("run(-print-path) = %d, stdout=%q, stderr=%q", code, out.String(), errBuf.String())
		}
	})

	t.Run("source_only_quiet_and_print_path", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		code := run(context.Background(), []string{"-source-only"}, &out, &errBuf, provisionRunner{
			repoRoot: func() (string, error) { return "/repo", nil },
			provisionSource: func(_ context.Context, root string) (string, error) {
				if root != "/repo" {
					t.Fatalf("root = %q, want /repo", root)
				}
				return "/repo/.ref/git", nil
			},
			provisionGit: func(context.Context, string) (string, error) {
				t.Fatal("unexpected provisionGit call under -source-only")
				return "", nil
			},
		})
		if code != 0 || out.Len() != 0 || errBuf.Len() != 0 {
			t.Fatalf("run(-source-only) = %d, stdout=%q, stderr=%q", code, out.String(), errBuf.String())
		}

		code = run(context.Background(), []string{"-source-only", "-print-path"}, &out, &errBuf, provisionRunner{
			repoRoot:        func() (string, error) { return "/repo", nil },
			provisionSource: func(context.Context, string) (string, error) { return "/repo/.ref/git", nil },
			provisionGit: func(context.Context, string) (string, error) {
				t.Fatal("unexpected provisionGit call under -source-only")
				return "", nil
			},
		})
		if code != 0 || out.String() != "/repo/.ref/git\n" || errBuf.Len() != 0 {
			t.Fatalf("run(-source-only -print-path) = %d, stdout=%q, stderr=%q", code, out.String(), errBuf.String())
		}
	})

	t.Run("invalid_flags_and_positional_args", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		code := run(context.Background(), []string{"-unknown-flag"}, &out, &errBuf, provisionRunner{})
		if code != 2 || !strings.Contains(errBuf.String(), "unknown-flag") {
			t.Fatalf("unknown flag = (%d, %q), want exit 2", code, errBuf.String())
		}

		errBuf.Reset()
		code = run(context.Background(), []string{"extra-arg"}, &out, &errBuf, provisionRunner{})
		if code != 2 || !strings.Contains(errBuf.String(), "unexpected positional arguments") {
			t.Fatalf("positional arg = (%d, %q), want exit 2", code, errBuf.String())
		}
	})

	t.Run("error_propagation", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		code := run(context.Background(), nil, &out, &errBuf, provisionRunner{
			repoRoot: func() (string, error) { return "", errors.New("no go.mod") },
		})
		if code != 1 || !strings.Contains(errBuf.String(), "no go.mod") {
			t.Fatalf("repoRoot error = (%d, %q), want exit 1", code, errBuf.String())
		}

		errBuf.Reset()
		code = run(context.Background(), []string{"-source-only", "-print-path"}, &out, &errBuf, provisionRunner{
			repoRoot:        func() (string, error) { return "/repo", nil },
			provisionSource: func(context.Context, string) (string, error) { return "", errors.New("source refused") },
		})
		if code != 1 || out.Len() != 0 || !strings.Contains(errBuf.String(), "source refused") {
			t.Fatalf("provisionSource error = (%d, stdout=%q, stderr=%q), want exit 1", code, out.String(), errBuf.String())
		}

		errBuf.Reset()
		code = run(context.Background(), []string{"-print-path"}, &out, &errBuf, provisionRunner{
			repoRoot:     func() (string, error) { return "/repo", nil },
			provisionGit: func(context.Context, string) (string, error) { return "", errors.New("build refused") },
		})
		if code != 1 || out.Len() != 0 || !strings.Contains(errBuf.String(), "build refused") {
			t.Fatalf("provisionGit error = (%d, stdout=%q, stderr=%q), want exit 1", code, out.String(), errBuf.String())
		}
	})
}
