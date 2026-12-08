package rerere

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	mergetext "github.com/greatliontech/git-go/merge/text"
)

// ResolveOptions configures pure read-only [Resolve] using plain scalar fields.
type ResolveOptions struct {
	Enabled    bool
	MarkerSize int
	Merge      mergetext.Options
	Path       string
}

// DefaultResolveOptions returns standard [ResolveOptions] (`Enabled: true`,
// `MarkerSize: 7`, [mergetext.DefaultOptions]).
func DefaultResolveOptions() ResolveOptions {
	return ResolveOptions{
		Enabled:    true,
		MarkerSize: mergetext.DefaultMarkerSize,
		Merge:      mergetext.DefaultOptions(),
	}
}

// ResolveResult holds the pure read-only replay outcome of [Resolve].
type ResolveResult struct {
	Disabled    bool
	HasConflict bool
	Settled     bool
	Identity    ConflictIdentity
	Variant     int
	HasVariant  bool
	MergedBytes []byte
	Thisimage   []byte
	Settlements []mergetext.Settlement
}

func effectiveMarkerSizeForPath(ctx context.Context, explicit int, mergeOpts mergetext.Options, path string) (int, error) {
	if mergeOpts.Attributes != nil && path != "" {
		pa, err := mergeOpts.Attributes.ResolveMergeAttributes(ctx, path)
		if err != nil {
			return 0, err
		}
		if pa.MarkerSize > 0 {
			return pa.MarkerSize, nil
		}
	}
	if explicit > 0 {
		return explicit, nil
	}
	if mergeOpts.MarkerSize > 0 {
		return mergeOpts.MarkerSize, nil
	}
	return mergetext.DefaultMarkerSize, nil
}

func replayMergeOptions(raw mergetext.Options, markerSize int) mergetext.Options {
	def := mergetext.DefaultOptions()
	mOpts := raw
	if mOpts.Algorithm == nil {
		mOpts.Algorithm = def.Algorithm
	}
	if markerSize > 0 {
		mOpts.MarkerSize = markerSize
	} else if mOpts.MarkerSize <= 0 {
		mOpts.MarkerSize = def.MarkerSize
	}
	if !mOpts.MaxInputSize.IsSet() {
		mOpts.MaxInputSize = def.MaxInputSize
	}
	if !mOpts.MaxResultSize.IsSet() {
		mOpts.MaxResultSize = def.MaxResultSize
	}
	// Replay always uses no favor and empty labels.
	mOpts.Favor = mergetext.FavorNone
	return mOpts
}

func runReplayThreeWay(
	ctx context.Context,
	mergeOpts mergetext.Options,
	markerSize int,
	path string,
	preimage, thisimage, postimage []byte,
) (mergetext.Result, error) {
	mOpts := replayMergeOptions(mergeOpts, markerSize)
	return mergetext.Merge(ctx, mOpts, mergetext.Request{
		Path:        path,
		Base:        preimage,
		Ours:        thisimage,
		Theirs:      postimage,
		BaseLabel:   "",
		OursLabel:   "",
		TheirsLabel: "",
	})
}

// Resolve normalizes installedBytes (after outbound conversion) into a
// `thisimage` and conflict identity, then tries replayable variants in store in
// increasing numeric order by merging `(Base: preimage, Ours: thisimage,
// Theirs: postimage)` without mutating any repository or store state.
func Resolve(
	ctx context.Context,
	store Store,
	installedBytes []byte,
	opts ResolveOptions,
) (ResolveResult, error) {
	if ctx == nil {
		panic("rerere: nil context.Context in Resolve is misuse")
	}
	if store == nil {
		return ResolveResult{}, &InvalidOptionsError{
			Operation: "Resolve",
			Option:    "Store",
			Reason:    "nil rerere.Store",
		}
	}
	if !store.Format().Valid() {
		return ResolveResult{}, &InvalidOptionsError{
			Operation: "Resolve",
			Option:    "Store.Format",
			Reason:    "unrecognized object.Format on Store",
		}
	}
	if opts.MarkerSize < 0 {
		return ResolveResult{}, &InvalidOptionsError{
			Operation: "Resolve",
			Option:    "MarkerSize",
			Value:     fmt.Sprintf("%d", opts.MarkerSize),
			Reason:    "negative MarkerSize",
		}
	}
	if err := ctx.Err(); err != nil {
		return ResolveResult{}, err
	}
	if !opts.Enabled {
		return ResolveResult{Disabled: true}, nil
	}

	mSize, err := effectiveMarkerSizeForPath(ctx, opts.MarkerSize, opts.Merge, opts.Path)
	if err != nil {
		return ResolveResult{}, err
	}
	norm, err := Normalize(ctx, installedBytes, NormalizeOptions{
		Format:     store.Format(),
		MarkerSize: mSize,
		Path:       opts.Path,
	})
	if err != nil {
		return ResolveResult{}, err
	}
	if !norm.HasConflict {
		return ResolveResult{HasConflict: false}, nil
	}

	variants, err := store.ListVariants(ctx, norm.Identity)
	if err != nil {
		return ResolveResult{}, wrapOpFailure("Resolve", opts.Path, norm.Identity, 0, false, err, nil, nil)
	}
	for _, vi := range variants {
		if err := ctx.Err(); err != nil {
			return ResolveResult{}, err
		}
		if vi.State != VariantReplayable {
			continue
		}
		preImg, pErr := store.ReadPreimage(ctx, norm.Identity, vi.Variant)
		if pErr != nil {
			return ResolveResult{}, wrapOpFailure("Resolve", opts.Path, norm.Identity, vi.Variant, true, pErr, nil, nil)
		}
		postImg, oErr := store.ReadPostimage(ctx, norm.Identity, vi.Variant)
		if oErr != nil {
			return ResolveResult{}, wrapOpFailure("Resolve", opts.Path, norm.Identity, vi.Variant, true, oErr, nil, nil)
		}
		mRes, mErr := runReplayThreeWay(ctx, opts.Merge, mSize, opts.Path, preImg.Bytes, norm.Normalized, postImg.Bytes)
		if mErr != nil {
			return ResolveResult{}, wrapOpFailure("Resolve", opts.Path, norm.Identity, vi.Variant, true, mErr, nil, nil)
		}
		if mRes.Clean {
			return ResolveResult{
				HasConflict: true,
				Settled:     true,
				Identity:    norm.Identity,
				Variant:     vi.Variant,
				HasVariant:  true,
				MergedBytes: bytes.Clone(mRes.Content),
				Thisimage:   bytes.Clone(norm.Normalized),
				Settlements: slices.Clone(mRes.Settlements),
			}, nil
		}
	}

	return ResolveResult{
		HasConflict: true,
		Settled:     false,
		Identity:    norm.Identity,
		Thisimage:   bytes.Clone(norm.Normalized),
	}, nil
}
