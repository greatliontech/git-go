package submodule_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorKindsAndStructuredErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-kinds",
	)

	sentinels := []submodule.ErrorKind{
		submodule.ErrUnsafeDeclaration,
		submodule.ErrOverlap,
		submodule.ErrUndeclared,
		submodule.ErrUsesGitDirectory,
		submodule.ErrLifecycleRefused,
		submodule.ErrProgramFailed,
	}
	for i := range sentinels {
		if sentinels[i].Error() == "" || sentinels[i].String() != sentinels[i].Error() {
			t.Fatalf("sentinel[%d] has unexpected Error()/String()", i)
		}
		for j := i + 1; j < len(sentinels); j++ {
			if sentinels[i] == sentinels[j] || errors.Is(sentinels[i], sentinels[j]) {
				t.Fatalf("sentinels[%d]=%q and sentinels[%d]=%q are not distinct", i, sentinels[i], j, sentinels[j])
			}
		}
	}

	rootCause := errors.New("underlying cause")

	cases := []struct {
		name     string
		err      error
		nilErr   error
		sentinel submodule.ErrorKind
		wantSub  string
		wantWrap error
	}{
		{
			name: "UnsafeDeclarationError",
			err: &submodule.UnsafeDeclarationError{
				Submodule: "../bad",
				Path:      "-p",
				URL:       "-u",
				Cause:     submodule.UnsafeDotDotName,
				Detail:    "bad name",
				Err:       rootCause,
			},
			nilErr:   (*submodule.UnsafeDeclarationError)(nil),
			sentinel: submodule.ErrUnsafeDeclaration,
			wantSub:  "cause=dotdot-name",
			wantWrap: rootCause,
		},
		{
			name: "OverlapError",
			err: &submodule.OverlapError{
				Submodule:            "hippo/hooks",
				Candidate:            "hippo/hooks",
				ConflictingSubmodule: "hippo",
				ConflictingPath:      "hippo",
				Reason:               "nested module",
			},
			nilErr:   (*submodule.OverlapError)(nil),
			sentinel: submodule.ErrOverlap,
			wantSub:  "conflictingSubmodule=\"hippo\"",
		},
		{
			name: "UndeclaredError",
			err: &submodule.UndeclaredError{
				Submodule: "sub",
				Path:      "deps/sub",
			},
			nilErr:   (*submodule.UndeclaredError)(nil),
			sentinel: submodule.ErrUndeclared,
			wantSub:  "path=\"deps/sub\"",
		},
		{
			name: "UsesGitDirectoryError",
			err: &submodule.UsesGitDirectoryError{
				Submodule: "sub",
				Path:      "deps/sub",
				GitDir:    "deps/sub/.git",
			},
			nilErr:   (*submodule.UsesGitDirectoryError)(nil),
			sentinel: submodule.ErrUsesGitDirectory,
			wantSub:  "gitdir=\"deps/sub/.git\"",
		},
		{
			name: "LifecycleRefusedError",
			err: &submodule.LifecycleRefusedError{
				Submodule:      "sub",
				Check:          "gitdir-validation",
				Key:            "submodule.sub.gitdir",
				Value:          "bad/path",
				Path:           "sub",
				RepositoryPath: "/tmp/repo",
				Detail:         "missing modules component",
				Err:            rootCause,
			},
			nilErr:   (*submodule.LifecycleRefusedError)(nil),
			sentinel: submodule.ErrLifecycleRefused,
			wantSub:  "check=\"gitdir-validation\"",
			wantWrap: rootCause,
		},
		{
			name: "ProgramFailedError",
			err: &submodule.ProgramFailedError{
				Submodule: "sub",
				Program:   "false",
				ExitCode:  7,
				Started:   true,
				Err:       rootCause,
			},
			nilErr:   (*submodule.ProgramFailedError)(nil),
			sentinel: submodule.ErrProgramFailed,
			wantSub:  "exit=7",
			wantWrap: rootCause,
		},
	}

	for _, tc := range cases {
		if !errors.Is(tc.err, tc.sentinel) {
			t.Fatalf("%s: errors.Is(err, %q) = false", tc.name, tc.sentinel)
		}
		if errors.Is(tc.nilErr, tc.sentinel) {
			t.Fatalf("%s: typed-nil matched sentinel %q", tc.name, tc.sentinel)
		}
		if tc.nilErr.Error() != tc.sentinel.Error() {
			t.Fatalf("%s: typed-nil Error() = %q, want %q", tc.name, tc.nilErr.Error(), tc.sentinel.Error())
		}
		for _, other := range sentinels {
			if other != tc.sentinel && errors.Is(tc.err, other) {
				t.Fatalf("%s unexpectedly matched %q", tc.name, other)
			}
		}
		if !strings.Contains(tc.err.Error(), tc.wantSub) {
			t.Fatalf("%s Error() = %q, missing %q", tc.name, tc.err.Error(), tc.wantSub)
		}
		if tc.wantWrap != nil && !errors.Is(tc.err, tc.wantWrap) {
			t.Fatalf("%s did not unwrap %v", tc.name, tc.wantWrap)
		}
	}

	// Verify empty structured errors and unstarted ProgramFailedError formatting.
	if got := (&submodule.UnsafeDeclarationError{}).Error(); got != submodule.ErrUnsafeDeclaration.Error() {
		t.Fatalf("empty UnsafeDeclarationError = %q", got)
	}
	if got := (&submodule.OverlapError{}).Error(); got != submodule.ErrOverlap.Error() {
		t.Fatalf("empty OverlapError = %q", got)
	}
	if got := (&submodule.UndeclaredError{}).Error(); got != submodule.ErrUndeclared.Error() {
		t.Fatalf("empty UndeclaredError = %q", got)
	}
	if got := (&submodule.UndeclaredError{Submodule: "s"}).Error(); !strings.Contains(got, "submodule=\"s\"") {
		t.Fatalf("submodule-only UndeclaredError = %q", got)
	}
	if got := (&submodule.UndeclaredError{Path: "p"}).Error(); !strings.Contains(got, "path=\"p\"") {
		t.Fatalf("path-only UndeclaredError = %q", got)
	}
	if got := (&submodule.UsesGitDirectoryError{}).Error(); got != submodule.ErrUsesGitDirectory.Error() {
		t.Fatalf("empty UsesGitDirectoryError = %q", got)
	}
	if got := (&submodule.LifecycleRefusedError{}).Error(); got != submodule.ErrLifecycleRefused.Error() {
		t.Fatalf("empty LifecycleRefusedError = %q", got)
	}
	unstarted := &submodule.ProgramFailedError{Submodule: "s", Program: "missing-bin", Started: false, Err: rootCause}
	if strings.Contains(unstarted.Error(), "exit=") {
		t.Fatalf("unstarted ProgramFailedError unexpectedly included exit code: %q", unstarted.Error())
	}
	if (*submodule.UnsafeDeclarationError)(nil).Unwrap() != nil ||
		(*submodule.LifecycleRefusedError)(nil).Unwrap() != nil ||
		(*submodule.ProgramFailedError)(nil).Unwrap() != nil {
		t.Fatal("typed-nil Unwrap() must return nil")
	}
	if (*submodule.UnsafeDeclarationError)(nil).Kind() != "" || (&submodule.UnsafeDeclarationError{}).Kind() != submodule.ErrUnsafeDeclaration ||
		(*submodule.OverlapError)(nil).Kind() != "" || (&submodule.OverlapError{}).Kind() != submodule.ErrOverlap ||
		(*submodule.UndeclaredError)(nil).Kind() != "" || (&submodule.UndeclaredError{}).Kind() != submodule.ErrUndeclared ||
		(*submodule.UsesGitDirectoryError)(nil).Kind() != "" || (&submodule.UsesGitDirectoryError{}).Kind() != submodule.ErrUsesGitDirectory ||
		(*submodule.LifecycleRefusedError)(nil).Kind() != "" || (&submodule.LifecycleRefusedError{}).Kind() != submodule.ErrLifecycleRefused ||
		(*submodule.ProgramFailedError)(nil).Kind() != "" || (&submodule.ProgramFailedError{}).Kind() != submodule.ErrProgramFailed {
		t.Fatal("Kind() mismatch across typed-nil and non-nil structured errors")
	}
}

func TestUnsafeCauseEnumInvariants(t *testing.T) {
	t.Parallel()

	if submodule.UnsafeCause(0).Valid() || submodule.UnsafeCause(0).String() != "unset" {
		t.Fatalf("zero UnsafeCause = (%v, %q), want (false, \"unset\")",
			submodule.UnsafeCause(0).Valid(), submodule.UnsafeCause(0).String())
	}
	if submodule.UnsafeCause(250).Valid() || !strings.HasPrefix(submodule.UnsafeCause(250).String(), "unsafe-cause(") {
		t.Fatalf("out-of-range UnsafeCause = (%v, %q)",
			submodule.UnsafeCause(250).Valid(), submodule.UnsafeCause(250).String())
	}

	causes := []struct {
		cause submodule.UnsafeCause
		name  string
	}{
		{submodule.UnsafeEmptyName, "empty-name"},
		{submodule.UnsafeDotDotName, "dotdot-name"},
		{submodule.UnsafeOptionPath, "option-path"},
		{submodule.UnsafeOptionURL, "option-url"},
		{submodule.UnsafeURLNewline, "url-newline"},
		{submodule.UnsafeURLDotDotTarget, "url-dotdot-target"},
		{submodule.UnsafeUnnormalizableURL, "unnormalizable-url"},
		{submodule.UnsafeCommandUpdate, "command-update"},
		{submodule.UnsafeSymlinkPath, "symlink-path"},
	}
	for _, tc := range causes {
		if !tc.cause.Valid() || tc.cause.String() != tc.name {
			t.Fatalf("cause %d = (Valid=%v, String=%q), want (true, %q)",
				tc.cause, tc.cause.Valid(), tc.cause.String(), tc.name)
		}
	}
}
