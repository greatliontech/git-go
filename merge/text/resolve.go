package text

import (
	"context"
	"slices"

	"github.com/greatliontech/git-go/diff/lines"
)

// ResolveRequest carries a conflicting [Region], its zero-based index among
// analyzed regions, and the three tokenized input versions passed to a
// [Resolver].
type ResolveRequest struct {
	Path        string
	Inner       bool
	Depth       int
	RegionIndex int
	Region      Region
	BaseLines   []lines.Line
	OursLines   []lines.Line
	TheirsLines []lines.Line
}

// Resolution describes a [Resolver]'s decision for one conflicting [Region]:
// either declining (`Settled == false`) or settling the conflict with `Lines`
// (`Settled == true`).
type Resolution struct {
	Settled   bool
	Lines     []lines.Line
	Mechanism string
	Favor     Favor
}

// Resolver decides whether to decline or settle an individual conflicting
// [Region].
type Resolver interface {
	ResolveRegion(ctx context.Context, req ResolveRequest) (Resolution, error)
}

// ResolverFunc adapts an ordinary function to [Resolver].
type ResolverFunc func(ctx context.Context, req ResolveRequest) (Resolution, error)

// ResolveRegion invokes f(ctx, req), or fails with [ErrInvalidMergeOptions]
// when f is nil.
func (f ResolverFunc) ResolveRegion(ctx context.Context, req ResolveRequest) (Resolution, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in ResolverFunc.ResolveRegion is misuse")
	}
	if f == nil {
		return Resolution{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Resolver",
			Reason: "nil ResolverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return Resolution{}, err
	}
	return f(ctx, req)
}

type favorResolver struct {
	favor Favor
}

// FavorResolver returns Git's default favor-based conflict [Resolver]:
// declining in inner merges (`Inner == true`, where effective favor is always
// [FavorNone]) or when favor is [FavorNone], and otherwise settling with ours'
// or theirs' lines.
func FavorResolver(favor Favor) Resolver {
	return favorResolver{favor: favor}
}

func (r favorResolver) ResolveRegion(ctx context.Context, req ResolveRequest) (Resolution, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in FavorResolver.ResolveRegion is misuse")
	}
	if !r.favor.Valid() {
		return Resolution{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Favor",
			Value:  r.favor.String(),
			Reason: "favor must be none, ours, or theirs",
		}
	}
	if err := ctx.Err(); err != nil {
		return Resolution{}, err
	}
	if err := validateSingleRegionBounds(SeamResolver, "favor", req.Path, req.RegionIndex, req.Region, len(req.BaseLines), len(req.OursLines), len(req.TheirsLines)); err != nil {
		return Resolution{}, err
	}
	if req.Inner || r.favor == FavorNone {
		return Resolution{Settled: false}, nil
	}
	switch r.favor {
	case FavorOurs:
		return Resolution{
			Settled:   true,
			Lines:     slices.Clone(req.OursLines[req.Region.Ours.Start:req.Region.Ours.End()]),
			Mechanism: "favor:ours",
			Favor:     FavorOurs,
		}, nil
	case FavorTheirs:
		return Resolution{
			Settled:   true,
			Lines:     slices.Clone(req.TheirsLines[req.Region.Theirs.Start:req.Region.Theirs.End()]),
			Mechanism: "favor:theirs",
			Favor:     FavorTheirs,
		}, nil
	default:
		return Resolution{Settled: false}, nil
	}
}

// OursResolver returns the ready-made ours [Resolver], equivalent to
// [FavorResolver]([FavorOurs]), declining in inner merges.
func OursResolver() Resolver {
	return FavorResolver(FavorOurs)
}

// TheirsResolver returns the ready-made theirs [Resolver], equivalent to
// [FavorResolver]([FavorTheirs]), declining in inner merges.
func TheirsResolver() Resolver {
	return FavorResolver(FavorTheirs)
}

type unionResolver struct{}

// UnionResolver returns the ready-made union [Resolver], settling each conflict
// with ours' lines followed by theirs' lines (terminating an incomplete final
// line of a non-empty ours portion with the region's marker EOL while
// preserving theirs' final-LF fact), including in inner merges.
func UnionResolver() Resolver {
	return unionResolver{}
}

func (unionResolver) ResolveRegion(ctx context.Context, req ResolveRequest) (Resolution, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in UnionResolver.ResolveRegion is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Resolution{}, err
	}
	if err := validateSingleRegionBounds(SeamResolver, "union", req.Path, req.RegionIndex, req.Region, len(req.BaseLines), len(req.OursLines), len(req.TheirsLines)); err != nil {
		return Resolution{}, err
	}
	oursPart := req.OursLines[req.Region.Ours.Start:req.Region.Ours.End()]
	theirsPart := req.TheirsLines[req.Region.Theirs.Start:req.Region.Theirs.End()]

	out := make([]lines.Line, 0, len(oursPart)+len(theirsPart))
	if len(oursPart) > 0 {
		out = append(out, oursPart...)
		last := &out[len(out)-1]
		if !last.HasFinalLF() {
			eol := MarkerEOL(req.BaseLines, req.OursLines, req.TheirsLines, req.Region.Ours.Start, req.Region.Theirs.Start)
			last.Raw += eol
		}
	}
	if len(theirsPart) > 0 {
		out = append(out, theirsPart...)
	}
	return Resolution{
		Settled:   true,
		Lines:     out,
		Mechanism: "union",
	}, nil
}
