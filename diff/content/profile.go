package content

import (
	"context"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
)

// TextconvInput holds the per-side parameters passed to a PathProfile's
// Textconv function.
type TextconvInput struct {
	Path             string
	SideID           object.ID
	Content          []byte
	AllowProgramExec bool
}

// TextconvFunc converts a comparison side's raw content bytes into text for
// line comparison.
type TextconvFunc func(ctx context.Context, input TextconvInput) ([]byte, error)

// PathProfile holds the resolved per-path content comparison profile combining
// binary classification, line-diff algorithm override, function-heading
// pattern, and optional text conversion.
type PathProfile struct {
	Name             string
	Binary           diff.BinaryMode
	Algorithm        lines.Algorithm
	Funcname         FuncnamePattern
	Textconv         TextconvFunc
	TextconvIdentity string
}

// DefaultProfile returns the default PathProfile ("default", diff.BinaryAuto).
func DefaultProfile() PathProfile {
	return PathProfile{
		Name:   "default",
		Binary: diff.BinaryAuto,
	}
}

// ProfileResolver resolves the per-path content comparison profile for path.
type ProfileResolver interface {
	ResolveProfile(ctx context.Context, path string) (PathProfile, error)
}

// ProfileResolverFunc adapts an ordinary function to ProfileResolver.
type ProfileResolverFunc func(ctx context.Context, path string) (PathProfile, error)

// ResolveProfile calls f(ctx, path).
func (f ProfileResolverFunc) ResolveProfile(ctx context.Context, path string) (PathProfile, error) {
	if f == nil {
		return DefaultProfile(), nil
	}
	return f(ctx, path)
}

// ResolveSideProfile resolves the effective PathProfile for path using
// resolver, returning DefaultProfile when resolver is nil or path is empty.
func ResolveSideProfile(ctx context.Context, resolver ProfileResolver, path string) (PathProfile, error) {
	if ctx == nil {
		panic("content: nil context.Context in ResolveSideProfile is misuse")
	}
	if err := ctx.Err(); err != nil {
		return PathProfile{}, err
	}
	if fn, ok := resolver.(ProfileResolverFunc); ok && fn == nil {
		resolver = nil
	}
	if resolver == nil || path == "" {
		return DefaultProfile(), nil
	}
	return resolver.ResolveProfile(ctx, path)
}

// ResolveEffectiveFuncname selects the active FuncnamePattern for a path pair:
// an explicit caller pattern takes precedence, then the old-side profile's
// pattern, then the new-side profile's pattern.
func ResolveEffectiveFuncname(explicit *FuncnamePattern, oldProfile, newProfile PathProfile) (FuncnamePattern, bool) {
	if explicit != nil && explicit.Pattern != "" {
		return *explicit, true
	}
	if oldProfile.Funcname.Pattern != "" {
		return oldProfile.Funcname, true
	}
	if newProfile.Funcname.Pattern != "" {
		return newProfile.Funcname, true
	}
	return FuncnamePattern{}, false
}

// ResolveEffectiveAlgorithm resolves the effective line-diff algorithm and its
// diagnostic name using stateless precedence: explicitAlg > profileAlg >
// configuredAlg > nil/"myers".
func ResolveEffectiveAlgorithm(explicitAlg, profileAlg, configuredAlg lines.Algorithm) (lines.Algorithm, string) {
	alg := explicitAlg
	if alg == nil {
		if profileAlg != nil {
			alg = profileAlg
		} else if configuredAlg != nil {
			alg = configuredAlg
		}
	}
	if alg == nil {
		return nil, "myers"
	}
	if named, ok := alg.(lines.NamedAlgorithm); ok {
		return alg, named.Name()
	}
	return alg, "custom"
}
