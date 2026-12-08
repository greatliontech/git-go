package config_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestErrorKindsAndStructuredErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-kinds",
		"REQ-config-error-origin",
		"REQ-config-conversion-origin",
	)

	sentinels := []error{
		config.ErrInvalidKey,
		config.ErrInvalidPattern,
		config.ErrInvalidConfig,
		config.ErrConflict,
		config.ErrStorageFailure,
	}

	// Pairwise distinctness of all sentinels.
	for i, s1 := range sentinels {
		if s1.Error() == "" {
			t.Fatalf("sentinel %d has empty Error()", i)
		}
		for j, s2 := range sentinels {
			if i != j && errors.Is(s1, s2) {
				t.Fatalf("sentinel %v falsely matched %v", s1, s2)
			}
		}
	}
	if got := config.ErrorKind("").Error(); !strings.Contains(got, "unspecified") {
		t.Fatalf("unexpected empty ErrorKind string: %q", got)
	}
	if (*config.InvalidKeyError)(nil).Kind() != "" || (*config.InvalidKeyError)(nil).Error() != "<nil>" ||
		(*config.InvalidPatternError)(nil).Kind() != "" || (*config.InvalidPatternError)(nil).Error() != "<nil>" ||
		(*config.SyntaxError)(nil).Kind() != "" || (*config.SyntaxError)(nil).Error() != "<nil>" ||
		(*config.ConversionError)(nil).Kind() != "" || (*config.ConversionError)(nil).Error() != "<nil>" ||
		(*config.IncludeError)(nil).Kind() != "" || (*config.IncludeError)(nil).Error() != "<nil>" ||
		(*config.InvalidEditError)(nil).Kind() != "" || (*config.InvalidEditError)(nil).Error() != "<nil>" ||
		(*config.ConflictError)(nil).Kind() != "" || (*config.ConflictError)(nil).Error() != "<nil>" ||
		(*config.StorageFailureError)(nil).Kind() != "" || (*config.StorageFailureError)(nil).Error() != "<nil>" {
		t.Fatal("nil config error pointer methods failed")
	}

	cause := errors.New("underlying cause")
	key := config.MustNewKey("core", "", "bare")
	sec := config.MustNewSection("remote", "origin")
	fileOrigin := config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  ".git/config",
		Line:  12,
	}

	cases := []struct {
		name       string
		err        error
		wantKind   error
		wantUnwrap error
		wantSubstr []string
	}{
		{
			name:       "InvalidKeyError key",
			err:        &config.InvalidKeyError{Input: "bad", Reason: "no dot"},
			wantKind:   config.ErrInvalidKey,
			wantSubstr: []string{"invalid key", `"bad"`, "no dot"},
		},
		{
			name:       "InvalidKeyError section",
			err:        &config.InvalidKeyError{Input: "bad!", IsSection: true},
			wantKind:   config.ErrInvalidKey,
			wantSubstr: []string{"invalid section", `"bad!"`},
		},
		{
			name:       "InvalidPatternError",
			err:        &config.InvalidPatternError{Pattern: "[", Err: cause},
			wantKind:   config.ErrInvalidPattern,
			wantUnwrap: cause,
			wantSubstr: []string{`"["`, "underlying cause"},
		},
		{
			name:       "InvalidPatternError nil cause",
			err:        &config.InvalidPatternError{Pattern: "["},
			wantKind:   config.ErrInvalidPattern,
			wantSubstr: []string{`"["`},
		},
		{
			name:       "SyntaxError with file and line",
			err:        &config.SyntaxError{Origin: fileOrigin, Detail: "unterminated quote"},
			wantKind:   config.ErrInvalidConfig,
			wantSubstr: []string{"line 12", ".git/config", "unterminated quote"},
		},
		{
			name:       "SyntaxError line only",
			err:        &config.SyntaxError{Origin: config.Origin{Line: 5}, Detail: "bad header"},
			wantKind:   config.ErrInvalidConfig,
			wantSubstr: []string{"line 5", "bad header"},
		},
		{
			name:       "SyntaxError name only",
			err:        &config.SyntaxError{Origin: config.Origin{Kind: config.OriginKindBlob, Name: "HEAD:.gitmodules"}, Detail: "bad"},
			wantKind:   config.ErrInvalidConfig,
			wantSubstr: []string{"HEAD:.gitmodules", "bad"},
		},
		{
			name:       "SyntaxError bare",
			err:        &config.SyntaxError{Detail: "partial BOM"},
			wantKind:   config.ErrInvalidConfig,
			wantSubstr: []string{"partial BOM"},
		},
		{
			name: "ConversionError with origin",
			err: &config.ConversionError{
				Key:    key,
				Type:   "bool",
				Value:  "maybe",
				Origin: fileOrigin,
				Detail: "not a boolean",
				Err:    cause,
			},
			wantKind:   config.ErrInvalidConfig,
			wantUnwrap: cause,
			wantSubstr: []string{"bool", `"maybe"`, "core.bare", ".git/config:12", "not a boolean"},
		},
		{
			name: "ConversionError valueless",
			err: &config.ConversionError{
				Key:       key,
				Type:      "int",
				Valueless: true,
				Detail:    "missing value",
			},
			wantKind:   config.ErrInvalidConfig,
			wantSubstr: []string{"int", "<valueless>", "core.bare", "missing value"},
		},
		{
			name: "ConversionError bare",
			err: &config.ConversionError{
				Key:   key,
				Type:  "int",
				Value: "abc",
			},
			wantKind:   config.ErrInvalidConfig,
			wantSubstr: []string{"int", `"abc"`, "core.bare"},
		},
		{
			name:       "IncludeError with origin",
			err:        &config.IncludeError{Origin: fileOrigin, Target: "a.cfg", Depth: 11, Detail: "max depth exceeded", Err: cause},
			wantKind:   config.ErrInvalidConfig,
			wantUnwrap: cause,
			wantSubstr: []string{`"a.cfg"`, ".git/config:12", "max depth exceeded"},
		},
		{
			name:       "IncludeError bare",
			err:        &config.IncludeError{Target: "rel.cfg", Detail: "relative include from non-file source"},
			wantKind:   config.ErrInvalidConfig,
			wantSubstr: []string{`"rel.cfg"`, "relative include"},
		},
		{
			name:       "InvalidEditError",
			err:        &config.InvalidEditError{Reason: "value contains NUL byte"},
			wantKind:   config.ErrInvalidConfig,
			wantSubstr: []string{"value contains NUL byte"},
		},
		{
			name:       "ConflictError key",
			err:        &config.ConflictError{Origin: fileOrigin, Key: &key, Matches: 2, Reason: "multiple entries match"},
			wantKind:   config.ErrConflict,
			wantSubstr: []string{"core.bare", ".git/config", "matches=2"},
		},
		{
			name:       "ConflictError section",
			err:        &config.ConflictError{Origin: fileOrigin, Section: &sec, Matches: 0, Reason: "no such section"},
			wantKind:   config.ErrConflict,
			wantSubstr: []string{"remote.origin", ".git/config", "matches=0"},
		},
		{
			name:       "ConflictError worktree",
			err:        &config.ConflictError{WorktreeID: "wt1", Reason: "worktreeConfig is disabled"},
			wantKind:   config.ErrConflict,
			wantSubstr: []string{`"wt1"`, "worktreeConfig is disabled"},
		},
		{
			name:       "ConflictError bare",
			err:        &config.ConflictError{Reason: "no matching entry"},
			wantKind:   config.ErrConflict,
			wantSubstr: []string{"no matching entry"},
		},
		{
			name:       "StorageFailureError with origin",
			err:        &config.StorageFailureError{Path: "inc.cfg", Origin: fileOrigin, Op: "read", Err: cause},
			wantKind:   config.ErrStorageFailure,
			wantUnwrap: cause,
			wantSubstr: []string{"read", `"inc.cfg"`, ".git/config:12"},
		},
		{
			name:       "StorageFailureError without origin",
			err:        &config.StorageFailureError{Path: ".git/config", Op: "open", Err: cause},
			wantKind:   config.ErrStorageFailure,
			wantUnwrap: cause,
			wantSubstr: []string{"open", `".git/config"`, "underlying cause"},
		},
		{
			name:       "StorageFailureError nil cause",
			err:        &config.StorageFailureError{Path: ".git/config", Op: "open"},
			wantKind:   config.ErrStorageFailure,
			wantSubstr: []string{"open", `".git/config"`},
		},
	}

	for _, tc := range cases {
		if !errors.Is(tc.err, tc.wantKind) {
			t.Fatalf("%s: errors.Is(%v, %v) = false", tc.name, tc.err, tc.wantKind)
		}
		for _, other := range sentinels {
			if other != tc.wantKind && errors.Is(tc.err, other) {
				t.Fatalf("%s: errors.Is(%v, %v) = true, want false", tc.name, tc.err, other)
			}
		}
		if tc.wantUnwrap != nil && !errors.Is(tc.err, tc.wantUnwrap) {
			t.Fatalf("%s: expected unwrap to match %v", tc.name, tc.wantUnwrap)
		}
		msg := tc.err.Error()
		for _, sub := range tc.wantSubstr {
			if !strings.Contains(msg, sub) {
				t.Fatalf("%s: Error() = %q, missing substring %q", tc.name, msg, sub)
			}
		}
	}
}

func TestErrorSentinelRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		in := rapid.String().Draw(rt, "input")
		reason := rapid.String().Draw(rt, "reason")
		err := &config.InvalidKeyError{Input: in, Reason: reason}
		if !errors.Is(err, config.ErrInvalidKey) {
			rt.Fatal("InvalidKeyError must match ErrInvalidKey")
		}
		if errors.Is(err, config.ErrInvalidConfig) || errors.Is(err, config.ErrConflict) {
			rt.Fatal("InvalidKeyError must not match other sentinels")
		}
	})
}
