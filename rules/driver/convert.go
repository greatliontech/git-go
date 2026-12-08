package driver

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
)

// DiagnosticRole identifies the driver step that produced a diagnostic message.
type DiagnosticRole string

const (
	// RoleTextconv identifies a text-conversion driver step.
	RoleTextconv DiagnosticRole = "textconv"
)

// Diagnostic carries stderr or diagnostic bytes produced by a driver
// invocation.
type Diagnostic struct {
	Driver string
	Role   DiagnosticRole
	Path   string
	Bytes  []byte
}

// DiagnosticSink receives driver diagnostic messages without writing to ambient
// standard streams.
type DiagnosticSink interface {
	ReportDiagnostic(diag Diagnostic)
}

// DiagnosticSinkFunc adapts a function to DiagnosticSink.
type DiagnosticSinkFunc func(diag Diagnostic)

// ReportDiagnostic calls f(diag) when f is non-nil.
func (f DiagnosticSinkFunc) ReportDiagnostic(diag Diagnostic) {
	if f == nil {
		return
	}
	f(diag)
}

// TextconvInput holds the parameters passed to a TextConverter.
type TextconvInput struct {
	Driver  string
	Command string
	Path    string
	SideID  object.ID
	Content []byte
}

// TextConverter converts a comparison side's raw content bytes into text for
// line comparison.
type TextConverter interface {
	ConvertText(ctx context.Context, input TextconvInput) (converted []byte, stderr []byte, err error)
}

// TextConverterFunc adapts a function to TextConverter.
type TextConverterFunc func(ctx context.Context, input TextconvInput) ([]byte, []byte, error)

// ConvertText calls f(ctx, input).
func (f TextConverterFunc) ConvertText(ctx context.Context, input TextconvInput) ([]byte, []byte, error) {
	if ctx == nil {
		panic("driver: nil context.Context in ConvertText is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		return nil, nil, &diff.CapabilityUnavailableError{
			Capability: "textconv",
			Role:       string(RoleTextconv),
			Reason:     "no TextConverter provided",
		}
	}
	return f(ctx, input)
}

// TextconvCacheKey uniquely identifies a cached text-conversion output by
// content object ID, driver name, and conversion command identity.
type TextconvCacheKey struct {
	ObjectID object.ID
	Driver   string
	Command  string
}

// IsValid reports whether k has a non-absent ObjectID and non-empty Command or
// Driver identity.
func (k TextconvCacheKey) IsValid() bool {
	return k.ObjectID.IsSet() && !k.ObjectID.IsAbsent() && (k.Command != "" || k.Driver != "")
}

// TextconvCache provides explicit caller-supplied caching of textconv outputs.
type TextconvCache interface {
	Lookup(ctx context.Context, key TextconvCacheKey) (converted []byte, ok bool, err error)
	Store(ctx context.Context, key TextconvCacheKey, converted []byte) error
}

func isCancelErr(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		(ctx.Err() != nil && errors.Is(err, ctx.Err()))
}

func wrapCacheStorageError(ctx context.Context, op, path string, err error) error {
	if isCancelErr(ctx, err) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if errors.Is(err, object.ErrStorageFailure) {
		return err
	}
	return fmt.Errorf("driver: textconv cache %s on %q: %w: %w", op, path, object.ErrStorageFailure, err)
}

// ConvertWithCache executes text conversion for input, consulting cache when
// cache is non-nil, cacheEnabled is true, and input.SideID is non-zero. A cache
// hit returns the cached bytes without invoking converter or consulting
// allowProgram.
//
// When requiresProgramPermission is true (i.e., converter is an external
// program adapter rather than an in-process caller function) and allowProgram
// is false, a cache miss fails with *ProgramRefusedError.
func ConvertWithCache(
	ctx context.Context,
	input TextconvInput,
	converter TextConverter,
	cache TextconvCache,
	cacheEnabled bool,
	requiresProgramPermission bool,
	allowProgram bool,
	sink DiagnosticSink,
) ([]byte, error) {
	if ctx == nil {
		panic("driver: nil context.Context in ConvertWithCache is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	key := TextconvCacheKey{
		ObjectID: input.SideID,
		Driver:   input.Driver,
		Command:  input.Command,
	}
	if cache != nil && cacheEnabled && key.IsValid() {
		cached, ok, err := cache.Lookup(ctx, key)
		if err != nil {
			return nil, wrapCacheStorageError(ctx, "lookup", input.Path, err)
		}
		if ok {
			return slices.Clone(cached), nil
		}
	}

	if requiresProgramPermission && !allowProgram {
		prog := input.Command
		if prog == "" {
			prog = input.Driver
		}
		return nil, &ProgramRefusedError{
			Program: prog,
			Role:    string(RoleTextconv),
			Path:    input.Path,
		}
	}

	if fn, ok := converter.(TextConverterFunc); ok && fn == nil {
		converter = nil
	}
	if fn, ok := sink.(DiagnosticSinkFunc); ok && fn == nil {
		sink = nil
	}
	if converter == nil {
		return nil, &diff.CapabilityUnavailableError{
			Capability: "textconv",
			Role:       string(RoleTextconv),
			Reason:     "no TextConverter provided",
		}
	}

	out, stderr, err := converter.ConvertText(ctx, input)
	if len(stderr) > 0 && sink != nil {
		sink.ReportDiagnostic(Diagnostic{
			Driver: input.Driver,
			Role:   RoleTextconv,
			Path:   input.Path,
			Bytes:  slices.Clone(stderr),
		})
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isCancelErr(ctx, err) {
			return nil, err
		}
		var refErr *ProgramRefusedError
		var capErr *diff.CapabilityUnavailableError
		var drvErr *DiffDriverFailedError
		if errors.As(err, &refErr) ||
			errors.As(err, &capErr) ||
			errors.As(err, &drvErr) ||
			errors.Is(err, object.ErrStorageFailure) {
			return nil, err
		}
		var extRef interface {
			error
			IsProgramRefusal() bool
		}
		if errors.As(err, &extRef) && extRef != nil && extRef.IsProgramRefusal() {
			prog := input.Command
			if prog == "" {
				prog = input.Driver
			}
			return nil, &ProgramRefusedError{
				Program: prog,
				Role:    string(RoleTextconv),
				Path:    input.Path,
				Cause:   err,
			}
		}
		return nil, &DiffDriverFailedError{
			Driver:  input.Driver,
			Program: input.Command,
			Role:    string(RoleTextconv),
			Path:    input.Path,
			Cause:   err,
		}
	}

	if cache != nil && cacheEnabled && key.IsValid() {
		if err := cache.Store(ctx, key, slices.Clone(out)); err != nil {
			return nil, wrapCacheStorageError(ctx, "store", input.Path, err)
		}
	}
	return out, nil
}
