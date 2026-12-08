package repo_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestNoIdentityError(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-identity",
		"REQ-config-identity-error",
	)

	if repo.ErrNoIdentity.Error() != "config/repo: no identity" {
		t.Fatalf("ErrNoIdentity.Error() = %q", repo.ErrNoIdentity.Error())
	}

	otherSentinels := []error{
		repo.ErrInvalidMergeConfig,
		repository.ErrUnsupportedFormat,
		host.ErrUntrusted,
		host.ErrProgramRefused,
		config.ErrInvalidKey,
		config.ErrInvalidPattern,
		config.ErrInvalidConfig,
		config.ErrConflict,
		config.ErrStorageFailure,
		cfgfile.ErrLockHeld,
		cfgfile.ErrOutcomeUnknown,
		check.ErrInvalidOptions,
		filetree.ErrOutsideRoot,
		lockfile.ErrLockHeld,
		object.ErrNotFound,
		reference.ErrInvalidName,
		gitdate.ErrInvalidDate,
	}

	for _, other := range otherSentinels {
		if errors.Is(repo.ErrNoIdentity, other) || errors.Is(other, repo.ErrNoIdentity) {
			t.Fatalf("ErrNoIdentity falsely matched %v", other)
		}
	}

	withDetail := &repo.NoIdentityError{
		Operation: "commit",
		Role:      repo.RoleAuthor,
		Detail:    "user.useConfigOnly is enabled",
	}
	if !errors.Is(withDetail, repo.ErrNoIdentity) {
		t.Fatalf("NoIdentityError did not match ErrNoIdentity: %v", withDetail)
	}
	for _, other := range otherSentinels {
		if errors.Is(withDetail, other) {
			t.Fatalf("NoIdentityError falsely matched %v", other)
		}
	}
	if !strings.HasPrefix(withDetail.Error(), "config/repo: ") ||
		!strings.Contains(withDetail.Error(), "commit") ||
		!strings.Contains(withDetail.Error(), "author") ||
		!strings.Contains(withDetail.Error(), "user.useConfigOnly is enabled") {
		t.Fatalf("withDetail.Error() = %q", withDetail.Error())
	}

	var extracted *repo.NoIdentityError
	if !errors.As(error(withDetail), &extracted) ||
		extracted.Operation != "commit" ||
		extracted.Role != repo.RoleAuthor ||
		extracted.Detail != "user.useConfigOnly is enabled" {
		t.Fatalf("errors.As extracted = %+v", extracted)
	}

	noDetail := &repo.NoIdentityError{
		Operation: "tag",
		Role:      repo.RoleTagger,
	}
	if got := noDetail.Error(); got != "config/repo: no tagger identity for tag" {
		t.Fatalf("noDetail.Error() = %q", got)
	}

	var nilErr *repo.NoIdentityError
	if nilErr.Kind() != "" || repo.ErrorKind("").Error() == "" {
		t.Fatalf("nil NoIdentityError.Kind() = %q", nilErr.Kind())
	}
	if got := nilErr.Error(); got != "<nil>" {
		t.Fatalf("nil NoIdentityError.Error() = %q, want <nil>", got)
	}
	if nilErr.Is(repo.ErrNoIdentity) || errors.Is(error(nilErr), repo.ErrNoIdentity) {
		t.Fatal("typed-nil *NoIdentityError matched ErrNoIdentity")
	}
}

func TestNoIdentityErrorProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-identity", "REQ-config-identity-error")

	roles := []repo.IdentityRole{
		repo.RoleAuthor,
		repo.RoleCommitter,
		repo.RoleTagger,
		repo.RoleReflog,
	}

	rapid.Check(t, func(rt *rapid.T) {
		op := rapid.StringMatching(`[a-z][a-z0-9-]{0,15}`).Draw(rt, "op")
		role := rapid.SampledFrom(roles).Draw(rt, "role")
		detail := rapid.StringMatching(`[a-zA-Z0-9 ._-]{0,24}`).Draw(rt, "detail")

		err := &repo.NoIdentityError{
			Operation: op,
			Role:      role,
			Detail:    detail,
		}
		if !errors.Is(err, repo.ErrNoIdentity) {
			rt.Fatalf("expected errors.Is(err, ErrNoIdentity) for %+v", err)
		}
		if errors.Is(err, repository.ErrUnsupportedFormat) {
			rt.Fatalf("NoIdentityError matched ErrUnsupportedFormat: %+v", err)
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "config/repo: no "+string(role)+" identity for "+op) {
			rt.Fatalf("unexpected Error() formatting: %q", msg)
		}
		if detail != "" && !strings.HasSuffix(msg, ": "+detail) {
			rt.Fatalf("missing detail suffix in %q", msg)
		}
	})
}

func TestInvalidMergeConfigErrorContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-config",
		"REQ-merge-commit-config",
		"REQ-merge-sequence-config",
	)

	var nilErr *repo.InvalidMergeConfigError
	if nilErr.Kind() != "" {
		t.Fatalf("nil InvalidMergeConfigError.Kind() = %q", nilErr.Kind())
	}
	if nilErr.Error() != "<nil>" {
		t.Fatalf("nil.Error() = %q, want <nil>", nilErr.Error())
	}
	if nilErr.Is(repo.ErrInvalidMergeConfig) || nilErr.Is(config.ErrInvalidConfig) {
		t.Fatal("nil.Is(ErrInvalidMergeConfig/ErrInvalidConfig) = true, want false")
	}
	if nilErr.Unwrap() != nil {
		t.Fatalf("nil.Unwrap() = %v, want nil", nilErr.Unwrap())
	}

	rootCause := errors.New("root failure")
	withKeyAndCause := &repo.InvalidMergeConfigError{
		Key:    config.MustNewKey("merge", "", "conflictStyle"),
		Value:  "bad",
		Reason: "unsupported style",
		Cause:  rootCause,
	}
	if !errors.Is(withKeyAndCause, repo.ErrInvalidMergeConfig) || !errors.Is(withKeyAndCause, config.ErrInvalidConfig) {
		t.Fatal("expected errors.Is(ErrInvalidMergeConfig) and errors.Is(config.ErrInvalidConfig)")
	}
	if errors.Is(withKeyAndCause, repo.ErrNoIdentity) {
		t.Fatal("InvalidMergeConfigError falsely matched ErrNoIdentity")
	}
	if !errors.Is(withKeyAndCause, rootCause) {
		t.Fatal("expected errors.Is(rootCause)")
	}
	if !strings.Contains(withKeyAndCause.Error(), "merge.conflictstyle") || !strings.Contains(withKeyAndCause.Error(), "bad") {
		t.Fatalf("unexpected Error(): %q", withKeyAndCause.Error())
	}

	withoutCause := &repo.InvalidMergeConfigError{
		Reason: "standalone failure",
	}
	if !errors.Is(withoutCause, repo.ErrInvalidMergeConfig) {
		t.Fatal("expected standalone error to match ErrInvalidMergeConfig")
	}
	if withoutCause.Unwrap() != repo.ErrInvalidMergeConfig {
		t.Fatalf("Unwrap() = %v, want ErrInvalidMergeConfig", withoutCause.Unwrap())
	}
}
