// Package host isolates all ambient operating-system inputs for git-go behind
// explicit, testable snapshots and authorization interfaces. Core repository,
// store, and transport packages never inspect process environment variables,
// working directories, ownership metadata, or external executables on their
// own; callers opt into host integration by passing values from package host
// directly or through config/file's LikeGitProfile.
//
// # Start Here
//
//   - [Environment], [SnapshotHostEnvironment], and [NewEnvironment]: capture
//     the live OS environment, working directory, home directory, UID, and
//     [Clock], or construct deterministic synthetic environments for tests.
//   - [ResolveDiscoveryEnv], [ResolveGlobalConfigPaths], and
//     [ResolveSystemConfigPath]: resolve Git discovery variables, ceiling
//     directories ([ParseCeilingDirectories]), and user or system configuration
//     file paths from an [Environment].
//   - [TrustChecker], [LikeGitOwnershipTrust], [TrustAll], and
//     [CheckDiscoveryTrust]: enforce Git-style directory ownership checks on
//     discovered repositories ([CandidateRepo]).
//   - [ProgramAuthorizer], [ProgramRunner], and [ProgramStreamer]: gate
//     external hook, filter, SSH, credential, and helper subprocesses by
//     [ProgramRole] using [DenyAllPrograms], [AllowProgramRoles],
//     [ExecProgramRunner], and [ExecProgramStreamer].
//   - [PIDLockOptions], [FindHookExecutable], and [ResolveKerberosSettings]:
//     supply host PID/hostname lock identity, locate hook executables, and
//     resolve Kerberos/SPN settings ([ResolveNegotiateSPNHost]).
package host

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
)

// ErrorKind classifies errors returned by package host.
type ErrorKind string

// String returns the canonical string form of k.
func (k ErrorKind) String() string { return string(k) }

// Error returns the error message for k.
func (k ErrorKind) Error() string { return string(k) }

// IsProgramRefusal reports whether k classifies a refused external program execution.
func (k ErrorKind) IsProgramRefusal() bool { return k == ErrProgramRefused }

const (
	// ErrUntrusted reports that the repository trust rule refused a discovered
	// or unchosen repository candidate.
	ErrUntrusted ErrorKind = "host: untrusted repository"

	// ErrProgramRefused reports that an operation reached a step at which it
	// would spawn an external program and the supplied program permission or
	// runner did not permit running it.
	ErrProgramRefused ErrorKind = "host: program refused"
)

// UntrustedError reports a repository candidate refused by a [TrustChecker].
type UntrustedError struct {
	Path   string
	Reason string
	Cause  error
}

// Kind returns [ErrUntrusted], or empty when e is nil.
func (e *UntrustedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrUntrusted
}

// Error formats the untrusted repository error message.
func (e *UntrustedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Reason != "" {
		return fmt.Sprintf("host: untrusted repository at %q: %s", e.Path, e.Reason)
	}
	return fmt.Sprintf("host: untrusted repository at %q", e.Path)
}

// Is matches [ErrUntrusted].
func (e *UntrustedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUntrusted
}

// Unwrap returns the underlying cause error, if any.
func (e *UntrustedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ProgramRefusedError reports a refused external program execution.
type ProgramRefusedError struct {
	Program string
	Role    ProgramRole
	Args    []string
	Origin  config.Origin
	Cause   error
}

// Kind returns [ErrProgramRefused], or empty when e is nil.
func (e *ProgramRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrProgramRefused
}

// Error formats the refused external program error message.
func (e *ProgramRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Origin.Name != "" {
		orig := e.Origin.Name
		if e.Origin.Kind != config.OriginKindUnknown {
			orig = e.Origin.Kind.String() + ":" + e.Origin.Name
		}
		return fmt.Sprintf("host: program %q refused for role %q (from %s)", e.Program, e.Role, orig)
	}
	return fmt.Sprintf("host: program %q refused for role %q", e.Program, e.Role)
}

// Is matches [ErrProgramRefused].
func (e *ProgramRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrProgramRefused
}

// Unwrap returns the underlying refusal error, if any.
func (e *ProgramRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsProgramRefusal reports whether e is a non-nil [*ProgramRefusedError],
// enabling callers in packages that do not import host to recognize terminal
// program refusals via an interface check without concealing them under
// optional fallback paths.
func (e *ProgramRefusedError) IsProgramRefusal() bool {
	return e != nil
}
