package file_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFileStoreErrorKindsAndStructuredErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-kinds",
		"REQ-config-edit-wait",
		"REQ-config-edit-unknown",
	)

	sentinels := []error{
		cfgfile.ErrLockHeld,
		cfgfile.ErrOutcomeUnknown,
	}
	otherSentinels := []error{
		config.ErrInvalidKey,
		config.ErrInvalidPattern,
		config.ErrInvalidConfig,
		config.ErrConflict,
		config.ErrStorageFailure,
		lockfile.ErrLockHeld,
		lockfile.ErrOutcomeUnknown,
	}
	for i, a := range sentinels {
		if a.Error() == "" {
			t.Fatalf("sentinel %d has empty Error()", i)
		}
		for j, b := range sentinels {
			if (i == j) != errors.Is(a, b) {
				t.Fatalf("errors.Is(%v, %v) = %v, want %v", a, b, errors.Is(a, b), i == j)
			}
		}
		for _, other := range otherSentinels {
			if errors.Is(a, other) || errors.Is(other, a) {
				t.Fatalf("sentinel %v unexpectedly matched %v", a, other)
			}
		}
	}

	cause := errors.New("underlying cause")

	held := &cfgfile.LockHeldError{Path: "/repo/.git/config.lock", Err: cause}
	if !errors.Is(held, cfgfile.ErrLockHeld) || !errors.Is(held, cause) || errors.Is(held, cfgfile.ErrOutcomeUnknown) {
		t.Fatalf("LockHeldError Is/Unwrap mismatch: %v", held)
	}
	if !strings.HasPrefix(held.Error(), "config/file:") || !strings.Contains(held.Error(), "/repo/.git/config.lock") || !strings.Contains(held.Error(), "underlying cause") {
		t.Fatalf("LockHeldError.Error() = %q", held.Error())
	}

	heldNoCause := &cfgfile.LockHeldError{Path: "/repo/.git/config.lock"}
	if !errors.Is(heldNoCause, cfgfile.ErrLockHeld) || errors.Is(heldNoCause, lockfile.ErrLockHeld) {
		t.Fatalf("LockHeldError(no cause) Is mismatch: %v", heldNoCause)
	}
	if !strings.HasPrefix(heldNoCause.Error(), "config/file:") || !strings.Contains(heldNoCause.Error(), "/repo/.git/config.lock") {
		t.Fatalf("LockHeldError(no cause).Error() = %q", heldNoCause.Error())
	}

	unknown := &cfgfile.OutcomeUnknownError{Path: "/repo/.git/config", RenameCompleted: true, Err: cause}
	if !errors.Is(unknown, cfgfile.ErrOutcomeUnknown) || !errors.Is(unknown, cause) || errors.Is(unknown, cfgfile.ErrLockHeld) {
		t.Fatalf("OutcomeUnknownError Is/Unwrap mismatch: %v", unknown)
	}
	if !strings.HasPrefix(unknown.Error(), "config/file:") || !strings.Contains(unknown.Error(), "/repo/.git/config") || !strings.Contains(unknown.Error(), "rename_completed=true") {
		t.Fatalf("OutcomeUnknownError.Error() = %q", unknown.Error())
	}

	// Typed-nil receiver guards on Kind(), Error(), Is(), and Unwrap().
	if got := cfgfile.ErrorKind("").Error(); !strings.Contains(got, "unspecified") {
		t.Fatalf("ErrorKind(\"\").Error() = %q", got)
	}
	var nilHeld *cfgfile.LockHeldError
	if nilHeld.Kind() != "" {
		t.Fatalf("nilHeld.Kind() = %q, want empty", nilHeld.Kind())
	}
	if got := nilHeld.Error(); got != "<nil>" {
		t.Fatalf("nilHeld.Error() = %q, want \"<nil>\"", got)
	}
	if nilHeld.Is(cfgfile.ErrLockHeld) || errors.Is(nilHeld, cfgfile.ErrLockHeld) {
		t.Fatal("nilHeld.Is(ErrLockHeld) = true, want false")
	}
	if nilHeld.Unwrap() != nil {
		t.Fatalf("nilHeld.Unwrap() = %v, want nil", nilHeld.Unwrap())
	}

	var nilUnknown *cfgfile.OutcomeUnknownError
	if nilUnknown.Kind() != "" {
		t.Fatalf("nilUnknown.Kind() = %q, want empty", nilUnknown.Kind())
	}
	if got := nilUnknown.Error(); got != "<nil>" {
		t.Fatalf("nilUnknown.Error() = %q, want \"<nil>\"", got)
	}
	if nilUnknown.Is(cfgfile.ErrOutcomeUnknown) || errors.Is(nilUnknown, cfgfile.ErrOutcomeUnknown) {
		t.Fatal("nilUnknown.Is(ErrOutcomeUnknown) = true, want false")
	}
	if nilUnknown.Unwrap() != nil {
		t.Fatalf("nilUnknown.Unwrap() = %v, want nil", nilUnknown.Unwrap())
	}
}

func TestFileStoreErrorSentinelRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-kinds",
		"REQ-config-edit-wait",
		"REQ-config-edit-unknown",
	)

	rapid.Check(t, func(rt *rapid.T) {
		path := rapid.StringMatching(`/[a-z0-9/._-]{1,24}`).Draw(rt, "path")
		renamed := rapid.Bool().Draw(rt, "renamed")
		withCause := rapid.Bool().Draw(rt, "withCause")
		var cause error
		if withCause {
			cause = errors.New("io-err")
		}

		held := &cfgfile.LockHeldError{Path: path, Err: cause}
		if !errors.Is(held, cfgfile.ErrLockHeld) || errors.Is(held, cfgfile.ErrOutcomeUnknown) {
			rt.Fatalf("LockHeldError sentinel classification failed for %q", path)
		}
		if withCause && !errors.Is(held, cause) {
			rt.Fatalf("LockHeldError failed to unwrap cause")
		}
		if !strings.Contains(held.Error(), path) {
			rt.Fatalf("LockHeldError.Error() = %q missing path %q", held.Error(), path)
		}

		unknown := &cfgfile.OutcomeUnknownError{Path: path, RenameCompleted: renamed, Err: cause}
		if !errors.Is(unknown, cfgfile.ErrOutcomeUnknown) || errors.Is(unknown, cfgfile.ErrLockHeld) {
			rt.Fatalf("OutcomeUnknownError sentinel classification failed for %q", path)
		}
		if withCause && !errors.Is(unknown, cause) {
			rt.Fatalf("OutcomeUnknownError failed to unwrap cause")
		}
		if !strings.Contains(unknown.Error(), path) {
			rt.Fatalf("OutcomeUnknownError.Error() = %q missing path %q", unknown.Error(), path)
		}
	})
}
