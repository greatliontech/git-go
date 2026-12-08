package driver

import "fmt"

// ErrorKind classifies errors produced by the driver package.
type ErrorKind string

// Error returns the error message for k.
func (k ErrorKind) Error() string { return string(k) }

// String returns the error message for k.
func (k ErrorKind) String() string { return string(k) }

// IsProgramRefusal reports whether k is [ErrProgramRefused].
func (k ErrorKind) IsProgramRefusal() bool { return k == ErrProgramRefused }

const (
	// ErrDiffDriverFailed indicates that a textconv driver failed during execution.
	ErrDiffDriverFailed ErrorKind = "driver: diff driver failed"
	// ErrProgramRefused indicates that invoking a textconv program was refused
	// because external program execution was not permitted.
	ErrProgramRefused ErrorKind = "driver: program refused"
)

// DiffDriverFailedError reports that a selected textconv driver failed or
// exited with a disallowed status.
type DiffDriverFailedError struct {
	Driver   string
	Program  string
	Role     string
	Path     string
	ExitCode int
	HasExit  bool
	Cause    error
}

// Kind returns [ErrDiffDriverFailed], or "" when e is nil.
func (e *DiffDriverFailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrDiffDriverFailed
}

// Error formats the diff driver failure error message.
func (e *DiffDriverFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.HasExit {
		return fmt.Sprintf("driver: %s driver %q (program %q) on %q exited with status %d",
			e.Role, e.Driver, e.Program, e.Path, e.ExitCode)
	}
	return fmt.Sprintf("driver: %s driver %q (program %q) on %q failed: %v",
		e.Role, e.Driver, e.Program, e.Path, e.Cause)
}

// Unwrap returns Cause if non-nil, or ErrDiffDriverFailed.
func (e *DiffDriverFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrDiffDriverFailed
}

// Is reports whether target matches ErrDiffDriverFailed.
func (e *DiffDriverFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrDiffDriverFailed
}

// ProgramRefusedError reports that running a textconv program was refused due
// to lack of permission.
type ProgramRefusedError struct {
	Program string
	Role    string
	Path    string
	Cause   error
}

// Kind returns [ErrProgramRefused], or "" when e is nil.
func (e *ProgramRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrProgramRefused
}

// Error formats the refused driver program error message.
func (e *ProgramRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil {
		return fmt.Sprintf("driver: program %q refused for role %s on path %q: %v", e.Program, e.Role, e.Path, e.Cause)
	}
	return fmt.Sprintf("driver: program %q refused for role %s on path %q", e.Program, e.Role, e.Path)
}

// Unwrap returns Cause if non-nil, or ErrProgramRefused.
func (e *ProgramRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrProgramRefused
}

// IsProgramRefusal reports whether e represents an external program execution
// permission refusal, matching the cross-package `IsProgramRefusal() bool`
// contract of `host.ProgramRefusedError`.
func (e *ProgramRefusedError) IsProgramRefusal() bool {
	return e != nil
}

// Is reports whether target matches ErrProgramRefused.
func (e *ProgramRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrProgramRefused
}
