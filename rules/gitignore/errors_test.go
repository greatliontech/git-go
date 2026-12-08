package gitignore_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestLimitExceededErrorBehaviorAndDistinctness(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-name-kind",
		"REQ-worktree-rules-ignore-size-result",
	)

	if got := gitignore.ErrLimitExceeded.Error(); got != "gitignore: rule limit exceeded" || gitignore.ErrLimitExceeded.String() != got {
		t.Fatalf("ErrLimitExceeded.Error()/String() = %q / %q", got, gitignore.ErrLimitExceeded.String())
	}

	errVal := &gitignore.LimitExceededError{
		Source: "info/exclude",
		Size:   gitignore.MaxIgnoreSourceSize + 1,
		Limit:  gitignore.MaxIgnoreSourceSize,
	}
	if !errors.Is(errVal, gitignore.ErrLimitExceeded) {
		t.Fatalf("LimitExceededError must match ErrLimitExceeded: %v", errVal)
	}

	var matched *gitignore.LimitExceededError
	if !errors.As(errVal, &matched) || *matched != *errVal {
		t.Fatalf("errors.As mismatch: got %+v, want %+v", matched, errVal)
	}

	msg := errVal.Error()
	if !strings.Contains(msg, "info/exclude") || !strings.Contains(msg, "104857601") || !strings.Contains(msg, "104857600") {
		t.Fatalf("LimitExceededError.Error() = %q", msg)
	}

	unnamed := &gitignore.LimitExceededError{
		Size:  gitignore.MaxIgnoreSourceSize + 5,
		Limit: gitignore.MaxIgnoreSourceSize,
	}
	if !errors.Is(unnamed, gitignore.ErrLimitExceeded) || !strings.Contains(unnamed.Error(), "104857605") {
		t.Fatalf("unnamed LimitExceededError = %q", unnamed.Error())
	}

	// Verify distinctness from other domain ErrorKind sentinels (REQ-worktree-rules-name-kind).
	otherSentinels := []error{
		worktree.ErrOutsideRoot,
		worktree.ErrNoEntry,
		worktree.ErrStorageFailure,
		object.ErrCapabilityUnavailable,
		object.ErrNotFound,
		index.ErrCorrupt,
	}
	for _, other := range otherSentinels {
		if errors.Is(errVal, other) || errors.Is(other, gitignore.ErrLimitExceeded) {
			t.Fatalf("ErrLimitExceeded collided with %v", other)
		}
	}

	var nilErr *gitignore.LimitExceededError
	var boxedNil error = nilErr
	if nilErr.Error() != gitignore.ErrLimitExceeded.Error() {
		t.Fatalf("nil LimitExceededError.Error() = %q", nilErr.Error())
	}
	if nilErr.Is(gitignore.ErrLimitExceeded) || errors.Is(boxedNil, gitignore.ErrLimitExceeded) {
		t.Fatal("nil *LimitExceededError must not match ErrLimitExceeded")
	}
	if nilErr.Kind() != "" || errVal.Kind() != gitignore.ErrLimitExceeded {
		t.Fatalf("LimitExceededError.Kind() = (%q, %q), want (\"\", %q)", nilErr.Kind(), errVal.Kind(), gitignore.ErrLimitExceeded)
	}

	// Verify value comparability of LimitExceededError.
	a := gitignore.LimitExceededError{Source: "x", Size: 10, Limit: 5}
	b := gitignore.LimitExceededError{Source: "x", Size: 10, Limit: 5}
	if a != b {
		t.Fatal("equal LimitExceededError values must compare equal")
	}
}

func TestRapidLimitExceededErrorProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		source := rapid.String().Draw(t, "source")
		size := rapid.Int64().Draw(t, "size")
		limit := rapid.Int64().Draw(t, "limit")

		e := &gitignore.LimitExceededError{
			Source: source,
			Size:   size,
			Limit:  limit,
		}
		if !errors.Is(e, gitignore.ErrLimitExceeded) {
			t.Fatal("LimitExceededError must always match ErrLimitExceeded")
		}
		if e.Error() == "" {
			t.Fatal("LimitExceededError.Error() must be non-empty")
		}
		var target *gitignore.LimitExceededError
		if !errors.As(e, &target) || *target != *e {
			t.Fatalf("errors.As mismatch: %+v vs %+v", target, e)
		}
	})
}
