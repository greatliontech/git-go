package regex

import (
	"context"
	"fmt"
)

type routerCompiler struct {
	routes   map[Dialect]Compiler
	fallback Compiler
}

func normalizeCompiler(c Compiler) Compiler {
	if c == nil {
		return nil
	}
	if fn, ok := c.(CompilerFunc); ok && fn == nil {
		return nil
	}
	return c
}

// NewRouter constructs a dialect-dispatching [Compiler] that forwards
// compilation requests for each registered [Dialect] in routes to its mapped
// [Compiler], delegating unmapped dialects to fallback when non-nil or failing
// with [*CapabilityUnavailableError] (`Capability: "dialect"`) otherwise.
func NewRouter(routes map[Dialect]Compiler, fallback Compiler) Compiler {
	var cloned map[Dialect]Compiler
	if len(routes) > 0 {
		cloned = make(map[Dialect]Compiler, len(routes))
		for d, comp := range routes {
			if norm := normalizeCompiler(comp); norm != nil {
				cloned[d] = norm
			}
		}
	}
	return &routerCompiler{
		routes:   cloned,
		fallback: normalizeCompiler(fallback),
	}
}

func (r *routerCompiler) Compile(ctx context.Context, pattern string, opts CompileOptions) (Matcher, error) {
	if ctx == nil {
		panic("regex: nil context.Context in Router.Compile is misuse")
	}
	if comp, ok := r.routes[opts.Dialect]; ok {
		return comp.Compile(ctx, pattern, opts)
	}
	if r.fallback != nil {
		return r.fallback.Compile(ctx, pattern, opts)
	}
	return nil, &CapabilityUnavailableError{
		Capability: "dialect",
		Dialect:    opts.Dialect,
		Detail:     fmt.Sprintf("no regex.Compiler registered for dialect %q", opts.Dialect),
	}
}
