// Package repo translates Git repository configuration keys across identity,
// diff/grep/patch/mail, object/pack/bitmap/commit-graph/fsck/maintenance,
// reference/branch/notes/tracking, merge/rerere/am/tag/hooks, and worktree/EOL/
// filter/rules/submodules into pure typed Go options and adapters.
package repo

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
)

// ErrorKind classifies errors returned by package repo.
type ErrorKind string

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return k.Error() }

// Error returns the error message for k.
func (k ErrorKind) Error() string {
	if k == "" {
		return "config/repo: unspecified error"
	}
	return string(k)
}

const (
	// ErrNoIdentity reports that an operation needed an author, committer, tagger,
	// or reflog identity and none was available.
	ErrNoIdentity ErrorKind = "config/repo: no identity"

	// ErrInvalidMergeConfig reports an invalid merge, commit, strategy-option,
	// or sequence configuration setting.
	ErrInvalidMergeConfig ErrorKind = "config/repo: invalid merge configuration"
)

// NoIdentityError reports that an operation could not resolve a required
// [github.com/greatliontech/git-go/object.Identity].
type NoIdentityError struct {
	Operation string
	Role      IdentityRole
	Detail    string
}

// Kind returns [ErrNoIdentity], or "" when e is nil.
func (e *NoIdentityError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrNoIdentity
}

// Error formats the missing-identity error message.
func (e *NoIdentityError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Detail != "" {
		return fmt.Sprintf("config/repo: no %s identity for %s: %s", e.Role, e.Operation, e.Detail)
	}
	return fmt.Sprintf("config/repo: no %s identity for %s", e.Role, e.Operation)
}

// Is matches [ErrNoIdentity].
func (e *NoIdentityError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrNoIdentity
}

// InvalidMergeConfigError reports an invalid merge, commit, strategy, or
// sequence configuration value along with its originating [config.Key] and
// [config.Origin].
type InvalidMergeConfigError struct {
	Key    config.Key
	Value  string
	Origin config.Origin
	Reason string
	Cause  error
}

// Kind returns [ErrInvalidMergeConfig], or "" when e is nil.
func (e *InvalidMergeConfigError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidMergeConfig
}

// Error formats the invalid merge configuration error message.
func (e *InvalidMergeConfigError) Error() string {
	if e == nil {
		return "<nil>"
	}
	keyName := e.Key.String()
	if keyName != "" {
		if e.Value != "" {
			if e.Cause != nil {
				return fmt.Sprintf("config/repo: invalid %s=%q: %s: %v", keyName, e.Value, e.Reason, e.Cause)
			}
			return fmt.Sprintf("config/repo: invalid %s=%q: %s", keyName, e.Value, e.Reason)
		}
		if e.Cause != nil {
			return fmt.Sprintf("config/repo: invalid %s: %s: %v", keyName, e.Reason, e.Cause)
		}
		return fmt.Sprintf("config/repo: invalid %s: %s", keyName, e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("config/repo: %s: %v", e.Reason, e.Cause)
	}
	return fmt.Sprintf("config/repo: %s", e.Reason)
}

// Is matches [ErrInvalidMergeConfig] and [config.ErrInvalidConfig].
func (e *InvalidMergeConfigError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidMergeConfig || target == config.ErrInvalidConfig
}

// Unwrap returns Cause if non-nil, or [ErrInvalidMergeConfig].
func (e *InvalidMergeConfigError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrInvalidMergeConfig
}
