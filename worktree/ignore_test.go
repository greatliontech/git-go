package worktree_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/worktree"
)

func TestIgnoreFuncAdapter(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	var nilIgnore worktree.IgnoreFunc
	ignored, err := nilIgnore.IsIgnored(ctx, "build/out", true)
	if err != nil || ignored {
		t.Fatalf("nil IgnoreFunc = (%v, %v), want (false, nil)", ignored, err)
	}

	fn := worktree.IgnoreFunc(func(_ context.Context, path string, isDir bool) (bool, error) {
		return isDir && strings.HasPrefix(path, "build"), nil
	})
	if got, err := fn.IsIgnored(ctx, "build", true); err != nil || !got {
		t.Fatalf("fn.IsIgnored(build, true) = (%v, %v), want (true, nil)", got, err)
	}
	if got, err := fn.IsIgnored(ctx, "build", false); err != nil || got {
		t.Fatalf("fn.IsIgnored(build, false) = (%v, %v), want (false, nil)", got, err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := nilIgnore.IsIgnored(cancelledCtx, "a", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled nil IgnoreFunc = %v, want context.Canceled", err)
	}
	if _, err := fn.IsIgnored(cancelledCtx, "build", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled IgnoreFunc = %v, want context.Canceled", err)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on nil context")
		}
	}()
	_, _ = fn.IsIgnored(nil, "a", false) //nolint:staticcheck // testing nil context guard
}
