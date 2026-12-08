// Package driver implements language diff drivers, built-in language heading
// pattern specifications, attribute-based driver and profile resolution, and
// open capability seams for textconv execution, caching, and diagnostic
// reporting.
package driver

import (
	"context"
	"maps"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/rules/attr"
)

// PatternSpec holds the immutable language pattern data for a built-in or
// configured diff driver.
type PatternSpec struct {
	Name     string
	Funcname content.FuncnamePattern
}

// Driver represents a resolved per-path diff driver combining pattern data,
// binary classification, algorithm override, and textconv settings.
type Driver struct {
	Name             string
	Binary           diff.BinaryMode
	Algorithm        lines.Algorithm
	Funcname         content.FuncnamePattern
	Textconv         TextConverter
	TextconvIdentity string
	TextconvCommand  string
	CacheTextconv    bool
}

// ResolveAttr resolves a path's evaluated `diff` attribute state against
// configuredDrivers (when non-nil) and the built-in language drivers,
// falling back to [Default] for unknown driver names or unspecified attributes.
//
// Boolean attribute states (`attr.Set` / `"true"` and `attr.Unset` / `"false"`)
// return synthetic drivers named `"text"` ([diff.BinaryText]) and `"binary"`
// ([diff.BinaryBinary]) without consulting configuredDrivers or built-in
// drivers.
func ResolveAttr(state attr.State, configuredDrivers map[string]Driver) Driver {
	switch state.Mode() {
	case attr.Set:
		return Driver{
			Name:   "text",
			Binary: diff.BinaryText,
		}
	case attr.Unset:
		return Driver{
			Name:   "binary",
			Binary: diff.BinaryBinary,
		}
	case attr.Value:
		val := state.Value()
		if val == "true" {
			return Driver{
				Name:   "text",
				Binary: diff.BinaryText,
			}
		}
		if val == "false" {
			return Driver{
				Name:   "binary",
				Binary: diff.BinaryBinary,
			}
		}
		if configuredDrivers != nil {
			if drv, ok := configuredDrivers[val]; ok {
				return drv
			}
		}
		if drv, ok := BuiltinDriver(val); ok {
			return drv
		}
		return Default()
	default:
		return Default()
	}
}

// ResolveEffectiveFuncname selects the active FuncnamePattern for a path pair:
// an explicit caller pattern takes precedence, then the old-side driver's
// pattern, then the new-side driver's pattern.
func ResolveEffectiveFuncname(explicit *content.FuncnamePattern, oldDriver, newDriver Driver) (content.FuncnamePattern, bool) {
	return content.ResolveEffectiveFuncname(
		explicit,
		content.PathProfile{Funcname: oldDriver.Funcname},
		content.PathProfile{Funcname: newDriver.Funcname},
	)
}

// ResolverOptions configures a per-path diff Driver and content.PathProfile
// Resolver over attr.Reader, configured drivers, and textconv seams.
type ResolverOptions struct {
	AttrReader                attr.Reader
	Drivers                   map[string]Driver
	ExplicitDriver            opt.Val[Driver]
	TextConverter             TextConverter
	TextconvCache             TextconvCache
	RequiresProgramPermission bool
	AllowProgramExecution     bool
	DiagnosticSink            DiagnosticSink
}

// DefaultResolverOptions returns zero-initialized [ResolverOptions].
func DefaultResolverOptions() ResolverOptions {
	return ResolverOptions{}
}

// Resolver resolves per-path Driver, content.PathProfile, and diff.BinaryMode
// values statelessly from Git `diff` attributes and configured drivers.
type Resolver struct {
	opts ResolverOptions
}

var _ content.ProfileResolver = (*Resolver)(nil)

// NewResolver constructs an immutable per-path Driver and ProfileResolver
// adapter from opts.
func NewResolver(opts ResolverOptions) *Resolver {
	cloned := opts
	if len(opts.Drivers) > 0 {
		cloned.Drivers = maps.Clone(opts.Drivers)
	} else {
		cloned.Drivers = nil
	}
	return &Resolver{opts: cloned}
}

// ResolveDriver resolves the effective Driver for path using ExplicitDriver,
// AttrReader, configured Drivers, and the built-in language drivers.
func (r *Resolver) ResolveDriver(ctx context.Context, path string) (Driver, error) {
	if ctx == nil {
		panic("driver: nil context.Context in Resolver.ResolveDriver is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Driver{}, err
	}
	if r == nil {
		return Default(), nil
	}
	if drv, ok := r.opts.ExplicitDriver.Get(); ok {
		return drv, nil
	}
	if r.opts.AttrReader == nil || path == "" {
		return Default(), nil
	}
	state, err := attr.QueryOptional(ctx, r.opts.AttrReader, path, "diff")
	if err != nil {
		return Driver{}, err
	}
	return ResolveAttr(state, r.opts.Drivers), nil
}

// ResolveProfile implements content.ProfileResolver by resolving the path's
// Driver and wiring ConvertWithCache when either Driver.Textconv or
// Driver.TextconvCommand is configured.
func (r *Resolver) ResolveProfile(ctx context.Context, path string) (content.PathProfile, error) {
	drv, err := r.ResolveDriver(ctx, path)
	if err != nil {
		return content.PathProfile{}, err
	}
	profile := content.PathProfile{
		Name:      drv.Name,
		Binary:    drv.Binary,
		Algorithm: drv.Algorithm,
		Funcname:  drv.Funcname,
	}
	hasInProcess := drv.Textconv != nil
	if fn, ok := drv.Textconv.(TextConverterFunc); ok && fn == nil {
		hasInProcess = false
	}
	if hasInProcess || drv.TextconvCommand != "" {
		var opts ResolverOptions
		if r != nil {
			opts = r.opts
		}
		converter := opts.TextConverter
		reqProgPerm := opts.RequiresProgramPermission
		cmdIdentity := drv.TextconvCommand
		if hasInProcess {
			converter = drv.Textconv
			reqProgPerm = false
			if drv.TextconvIdentity != "" {
				cmdIdentity = drv.TextconvIdentity
			}
		} else if drv.TextconvIdentity != "" {
			cmdIdentity = drv.TextconvIdentity
		}
		profile.TextconvIdentity = drv.Name + "\x00" + cmdIdentity
		profile.Textconv = func(ctx context.Context, in content.TextconvInput) ([]byte, error) {
			return ConvertWithCache(
				ctx,
				TextconvInput{
					Driver:  drv.Name,
					Command: cmdIdentity,
					Path:    in.Path,
					SideID:  in.SideID,
					Content: in.Content,
				},
				converter,
				opts.TextconvCache,
				drv.CacheTextconv,
				reqProgPerm,
				opts.AllowProgramExecution || in.AllowProgramExec,
				opts.DiagnosticSink,
			)
		}
	}
	return profile, nil
}

// ResolveBinaryMode resolves the explicit or automatic diff.BinaryMode for path
// (implicitly satisfying diff.BinaryResolver without importing diff).
func (r *Resolver) ResolveBinaryMode(ctx context.Context, path string) (diff.BinaryMode, error) {
	drv, err := r.ResolveDriver(ctx, path)
	if err != nil {
		return diff.BinaryAuto, err
	}
	return drv.Binary, nil
}
