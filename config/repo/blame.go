package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/blame"
)

// BlameConfig holds the semantic blame settings translated from
// `diff.algorithm`, `diff.indentHeuristic`, and `blame.ignoreRevsFile`.
//
// Display-only `blame.*` presentation keys (`blame.coloring`, `blame.date`,
// `blame.blankBoundary`, `blame.showRoot`, `blame.showEmail`,
// `blame.markUnblamableLines`, `blame.markIgnoredLines`, `color.blame.*`) and
// `diff.renames` do not affect structured attribution and are ignored.
type BlameConfig struct {
	Algorithm       lines.Algorithm
	IndentHeuristic bool
	IgnoreRevsFiles []string
}

// DefaultBlameConfig returns [BlameConfig] initialized with standard blame
// configuration defaults: Myers diff algorithm, indent heuristic enabled, and
// no configured ignore-revs files.
func DefaultBlameConfig() BlameConfig {
	return BlameConfig{
		Algorithm:       lines.Myers(),
		IndentHeuristic: true,
	}
}

// ApplyToOptions returns opts with c's resolved line-diff algorithm and indent
// heuristic applied.
func (c BlameConfig) ApplyToOptions(opts blame.Options) blame.Options {
	if c.Algorithm != nil {
		opts.Algorithm = c.Algorithm
	}
	opts.IndentHeuristic = c.IndentHeuristic
	return opts
}

// BlameOverrides supplies optional explicit caller overrides to
// [TranslateBlameConfigWithOverrides]. A non-nil Algorithm overrides
// `diff.algorithm`, and a set IndentHeuristic overrides `diff.indentHeuristic`.
type BlameOverrides struct {
	Algorithm       lines.Algorithm
	IndentHeuristic opt.Toggle
}

// DefaultBlameOverrides returns baseline zero-value [BlameOverrides].
func DefaultBlameOverrides() BlameOverrides {
	return BlameOverrides{}
}

// TranslateBlameConfig translates `blame.ignoreRevsFile`, `diff.algorithm`, and
// `diff.indentHeuristic` from view under pctx into [BlameConfig].
func TranslateBlameConfig(
	ctx context.Context,
	view *config.View,
	pctx config.PathContext,
) (BlameConfig, error) {
	return TranslateBlameConfigWithOverrides(ctx, view, pctx, BlameOverrides{})
}

// TranslateBlameConfigWithOverrides translates semantic blame configuration
// keys from view under pctx and applies any explicit fields selected in
// overrides.
//
// Entries of `blame.ignoreRevsFile` whose `:(optional)` path is absent are
// omitted, whereas explicit empty `""` entries are retained in IgnoreRevsFiles
// so [ResolveBlameIgnoreRevs] clears earlier file-derived IDs.
func TranslateBlameConfigWithOverrides(
	ctx context.Context,
	view *config.View,
	pctx config.PathContext,
	overrides BlameOverrides,
) (BlameConfig, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context is misuse")
	}
	if fn, ok := overrides.Algorithm.(lines.AlgorithmFunc); ok && fn == nil {
		return BlameConfig{}, &blame.InvalidOptionsError{
			Option: "Algorithm",
			Reason: "nil AlgorithmFunc",
		}
	}
	if !overrides.IndentHeuristic.Valid() {
		return BlameConfig{}, &blame.InvalidOptionsError{
			Option: "IndentHeuristic",
			Value:  overrides.IndentHeuristic.String(),
			Reason: "invalid opt.Toggle value",
		}
	}
	if err := ctx.Err(); err != nil {
		return BlameConfig{}, err
	}

	out := DefaultBlameConfig()

	if overrides.Algorithm != nil {
		out.Algorithm = overrides.Algorithm
	} else if view != nil {
		entry, ok, _, err := config.LookupEffectiveContext(ctx, *view, config.MustNewKey("diff", "", "algorithm"), config.SelectAllValues())
		if err != nil {
			return BlameConfig{}, err
		}
		if ok {
			val, sErr := entry.StringValue()
			if sErr != nil {
				return BlameConfig{}, sErr
			}
			alg, valid := ParseAlgorithmName(val)
			if !valid {
				return BlameConfig{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "diff.algorithm",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("unknown value %q for %s", val, entry.Key.String()),
				}
			}
			out.Algorithm = alg
		}
	}

	if v, ok := overrides.IndentHeuristic.Get(); ok {
		out.IndentHeuristic = v
	} else if view != nil {
		entry, ok, _, err := config.LookupEffectiveContext(ctx, *view, config.MustNewKey("diff", "", "indentHeuristic"), config.SelectAllValues())
		if err != nil {
			return BlameConfig{}, err
		}
		if ok {
			b, bErr := entry.Bool()
			if bErr != nil {
				return BlameConfig{}, bErr
			}
			out.IndentHeuristic = b
		}
	}

	if view != nil {
		entries, _, err := config.LookupAllEffectiveContext(ctx, *view, config.MustNewKey("blame", "", "ignoreRevsFile"), config.SelectAllValues())
		if err != nil {
			return BlameConfig{}, err
		}
		for _, entry := range entries {
			path, present, pErr := entry.Path(ctx, pctx)
			if pErr != nil {
				return BlameConfig{}, pErr
			}
			if !present {
				continue
			}
			out.IgnoreRevsFiles = append(out.IgnoreRevsFiles, path)
		}
	}

	return out, nil
}

// IgnoreFileReader reads raw skip-list bytes for a non-empty ignore-revs file
// path supplied to [ResolveBlameIgnoreRevs].
type IgnoreFileReader interface {
	ReadIgnoreFile(ctx context.Context, path string) ([]byte, error)
}

// IgnoreFileReaderFunc adapts an ordinary function to [IgnoreFileReader].
type IgnoreFileReaderFunc func(ctx context.Context, path string) ([]byte, error)

// ReadIgnoreFile calls f(ctx, path), failing with [*blame.InvalidOptionsError]
// when f is nil.
func (f IgnoreFileReaderFunc) ReadIgnoreFile(ctx context.Context, path string) ([]byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context is misuse")
	}
	if f == nil {
		return nil, &blame.InvalidOptionsError{
			Option: "IgnoreFileReader",
			Reason: "nil IgnoreFileReaderFunc",
		}
	}
	return f(ctx, path)
}

// RevisionResolver resolves an explicit ignored-revision specification (such as
// a branch, tag, or revision expression) to an [object.ID] for
// [ResolveBlameIgnoreRevs].
type RevisionResolver interface {
	ResolveRevision(ctx context.Context, spec string) (object.ID, error)
}

// RevisionResolverFunc adapts an ordinary function to [RevisionResolver].
type RevisionResolverFunc func(ctx context.Context, spec string) (object.ID, error)

// ResolveRevision calls f(ctx, spec), failing with [*blame.InvalidOptionsError]
// when f is nil.
func (f RevisionResolverFunc) ResolveRevision(ctx context.Context, spec string) (object.ID, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context is misuse")
	}
	if f == nil {
		return object.ID{}, &blame.InvalidOptionsError{
			Option: "RevisionResolver",
			Reason: "nil RevisionResolverFunc",
		}
	}
	return f(ctx, spec)
}

// ResolveBlameIgnoreRevs resolves configured ignore-revs files, explicit
// ignore-revs files, and explicit ignored revision specs into deduplicated
// peeled commit IDs in first-seen order.
//
// Configured files are processed before explicit files: an empty `""` path
// clears all earlier file-derived IDs, non-empty paths are read via files and
// parsed via [blame.ParseIgnoreRevs] (propagating read and malformed-hex errors
// while skipping valid hex IDs whose objects are absent or non-commits).
// Explicit revisions in explicitRevs are resolved via resolver (or full-length
// hex parsing when resolver is nil) and verified/peeled to commits in objs
// under [promisor.WithoutFetch], failing with [*blame.InvalidOptionsError] if
// unresolved, missing, promised, or non-commit.
func ResolveBlameIgnoreRevs(
	ctx context.Context,
	objs object.Reader,
	format object.Format,
	files IgnoreFileReader,
	resolver RevisionResolver,
	configuredFiles []string,
	explicitFiles []string,
	explicitRevs []string,
) ([]object.ID, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context is misuse")
	}
	if fn, ok := files.(IgnoreFileReaderFunc); ok && fn == nil {
		return nil, &blame.InvalidOptionsError{
			Option: "IgnoreFileReader",
			Reason: "nil IgnoreFileReaderFunc",
		}
	}
	if fn, ok := resolver.(RevisionResolverFunc); ok && fn == nil {
		return nil, &blame.InvalidOptionsError{
			Option: "RevisionResolver",
			Reason: "nil RevisionResolverFunc",
		}
	}

	if !format.Valid() {
		return nil, &blame.InvalidOptionsError{
			Option: "Format",
			Value:  format.String(),
			Reason: "invalid object format",
			Cause:  &object.InvalidIDError{Format: format},
		}
	}
	if objs == nil {
		return nil, &blame.InvalidOptionsError{
			Option: "Objects",
			Reason: "nil object.Reader",
			Cause:  &object.InvalidLookupArgumentError{},
		}
	}
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format() != object.FormatUnset {
		if !f.Format().Valid() {
			return nil, &blame.InvalidOptionsError{
				Option: "Objects",
				Value:  f.Format().String(),
				Reason: "invalid object store hash format",
				Cause:  &object.InvalidIDError{Format: f.Format()},
			}
		}
		if f.Format() != format {
			return nil, &blame.InvalidOptionsError{
				Option: "Format",
				Value:  format.String(),
				Reason: "format does not match object store format",
				Cause:  &object.FormatMismatchError{Expected: f.Format(), Actual: format},
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var fileIDs []object.ID
	processFile := func(path string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == "" {
			fileIDs = nil
			return nil
		}
		if files == nil {
			return &blame.InvalidOptionsError{
				Option: "IgnoreFileReader",
				Value:  path,
				Reason: "nil IgnoreFileReader for non-empty ignore-revs file",
			}
		}
		data, err := files.ReadIgnoreFile(ctx, path)
		if err != nil {
			if isBlameContextErr(ctx, err) {
				return ctx.Err()
			}
			return err
		}
		parsed, err := blame.ParseIgnoreRevs(ctx, objs, format, data)
		if err != nil {
			return err
		}
		fileIDs = append(fileIDs, parsed...)
		return nil
	}

	for _, path := range configuredFiles {
		if err := processFile(path); err != nil {
			return nil, err
		}
	}
	for _, path := range explicitFiles {
		if err := processFile(path); err != nil {
			return nil, err
		}
	}

	localCtx := promisor.WithoutFetch(ctx)
	var explicitIDs []object.ID
	for _, spec := range explicitRevs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if spec == "" {
			return nil, &blame.InvalidOptionsError{
				Option: "IgnoreRevs",
				Value:  spec,
				Reason: "empty revision specification",
			}
		}

		var id object.ID
		if resolver != nil {
			resolved, rErr := resolver.ResolveRevision(ctx, spec)
			if rErr != nil {
				if isBlameContextErr(ctx, rErr) {
					return nil, ctx.Err()
				}
				if errors.Is(rErr, object.ErrCorrupt) || errors.Is(rErr, object.ErrStorageFailure) {
					return nil, rErr
				}
				return nil, &blame.InvalidOptionsError{
					Option: "IgnoreRevs",
					Value:  spec,
					Reason: "cannot resolve ignored revision",
					Cause:  rErr,
				}
			}
			if !resolved.IsSet() || resolved.IsNull() {
				return nil, &blame.InvalidOptionsError{
					Option: "IgnoreRevs",
					Value:  spec,
					Reason: "resolved ignored revision is unset or null",
					Cause:  &object.InvalidLookupArgumentError{ID: resolved},
				}
			}
			if !resolved.Format().Valid() || resolved.Format() != format {
				return nil, &blame.InvalidOptionsError{
					Option: "IgnoreRevs",
					Value:  spec,
					Reason: "resolved ignored revision format mismatch",
					Cause:  &object.FormatMismatchError{Expected: format, Actual: resolved.Format(), ID: resolved},
				}
			}
			id = resolved
		} else {
			if len(spec) != format.HexSize() {
				return nil, &blame.InvalidOptionsError{
					Option: "IgnoreRevs",
					Value:  spec,
					Reason: "invalid revision object ID",
				}
			}
			parsedID, pErr := object.ParseID(format, strings.ToLower(spec))
			if pErr != nil || !parsedID.IsSet() || parsedID.IsNull() {
				return nil, &blame.InvalidOptionsError{
					Option: "IgnoreRevs",
					Value:  spec,
					Reason: "invalid revision object ID",
					Cause:  pErr,
				}
			}
			id = parsedID
		}

		obj, oErr := objs.Object(localCtx, id)
		if oErr != nil {
			if isBlameContextErr(ctx, oErr) {
				return nil, ctx.Err()
			}
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				return nil, &blame.InvalidOptionsError{
					Option: "IgnoreRevs",
					Value:  spec,
					Reason: "ignored revision not found",
					Cause:  oErr,
				}
			}
			return nil, oErr
		}
		obj = object.BindReader(obj, objs)
		commit, cErr := revision.PeelToCommit(localCtx, obj)
		if cErr != nil {
			if isBlameContextErr(ctx, cErr) {
				return nil, ctx.Err()
			}
			if errors.Is(cErr, object.ErrUnexpectedObjectType) || errors.Is(cErr, object.ErrNotFound) || errors.Is(cErr, promisor.ErrPromised) {
				return nil, &blame.InvalidOptionsError{
					Option: "IgnoreRevs",
					Value:  spec,
					Reason: "ignored revision does not resolve to a commit",
					Cause:  cErr,
				}
			}
			return nil, cErr
		}
		explicitIDs = append(explicitIDs, commit.ID())
	}

	total := len(fileIDs) + len(explicitIDs)
	if total == 0 {
		return nil, nil
	}
	seen := make(map[object.ID]struct{}, total)
	out := make([]object.ID, 0, total)
	for _, id := range fileIDs {
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	for _, id := range explicitIDs {
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, nil
}

func isBlameContextErr(ctx context.Context, err error) bool {
	return ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}
