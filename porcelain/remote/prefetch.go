package remote

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// RewritePrefetchSpecs rewrites fetch [refspec.Spec] values for `prefetch`:
// retains negative refspecs, discards positive refspecs without destinations
// and those whose sources begin `refs/tags/`, rewrites each remaining
// destination D to `refs/prefetch/` followed by D with its leading `refs/`
// removed when present (without shorthand qualification), and forces those
// positive mappings.
func RewritePrefetchSpecs(specs []refspec.Spec, format object.Format) ([]refspec.Spec, error) {
	effFmt := cmp.Or(format, object.SHA1)
	if !effFmt.Valid() {
		return nil, &refspec.InvalidRefspecError{
			Mode:   refspec.ModeFetch,
			Field:  "format",
			Reason: "format must be SHA1 or SHA256",
		}
	}
	var out []refspec.Spec
	for _, s := range specs {
		if s.Mode() != refspec.ModeFetch {
			return nil, &refspec.InvalidRefspecError{
				Raw:    s.Provenance(),
				Mode:   s.Mode(),
				Field:  "Mode",
				Reason: "RewritePrefetchSpecs requires ModeFetch refspecs",
			}
		}
		if s.Negative() {
			out = append(out, s)
			continue
		}
		src := s.Source()
		if s.SourceKind() == refspec.SourcePattern {
			srcPat, _ := s.SourcePattern()
			src = srcPat.String()
		}
		if strings.HasPrefix(src, "refs/tags/") {
			continue
		}
		switch s.DestinationKind() {
		case refspec.DestName:
			dst := s.Destination()
			if dst == "" {
				continue
			}
			rewrittenDst := "refs/prefetch/" + strings.TrimPrefix(dst, "refs/")
			ds := refspec.DirectSpec{
				Mode:            refspec.ModeFetch,
				Force:           true,
				SourceKind:      s.SourceKind(),
				Source:          s.Source(),
				DestinationKind: refspec.DestName,
				Destination:     rewrittenDst,
			}
			if id, ok := s.ExactObjectID(); ok {
				ds.SourceID = id
			}
			rs, err := refspec.Construct(ds, effFmt)
			if err != nil {
				return nil, err
			}
			out = append(out, rs)

		case refspec.DestPattern:
			srcPat, _ := s.SourcePattern()
			dstPat, _ := s.DestinationPattern()
			rewrittenPref := "refs/prefetch/" + strings.TrimPrefix(dstPat.Prefix, "refs/")
			rs, err := refspec.Construct(refspec.DirectSpec{
				Mode:            refspec.ModeFetch,
				Force:           true,
				SourceKind:      refspec.SourcePattern,
				SourcePattern:   srcPat,
				DestinationKind: refspec.DestPattern,
				DestPattern: refspec.WildcardPattern{
					Prefix: rewrittenPref,
					Suffix: dstPat.Suffix,
				},
			}, effFmt)
			if err != nil {
				return nil, err
			}
			out = append(out, rs)
		default:
			continue
		}
	}
	return out, nil
}

// PrefetchOptions configures [Prefetch] over single-source-of-truth object and
// reference capabilities paired with [DefaultPrefetchOptions].
type PrefetchOptions struct {
	Format              object.Format
	Remotes             []Remote
	Peers               map[string]transport.Peer
	Dial                transport.DialOptions
	Transfer            FetchTransferOptions
	BundleBootstrap     opt.Val[BundleBootstrapConfig]
	Objects             object.Reader
	Persister           object.Persister
	Publisher           pack.IndexedPackPublisher
	LocalReferences     transport.ReferenceSource
	Updater             reference.Updater
	Validator           reference.Validator
	Shallow             shallow.Store
	Promisor            promisor.Persister
	GraphAccelerator    revision.GraphAccelerator
	BlobResolver        revision.BlobExpressionResolver
	SparsePatternParser pattern.PathPatternParser
	GlobCompiler        pattern.GlobCompiler
	Committer           object.Identity
	Events              transport.EventSink
}

// DefaultPrefetchOptions returns standard [PrefetchOptions].
func DefaultPrefetchOptions() PrefetchOptions {
	return PrefetchOptions{
		Dial:     transport.DefaultDialOptions(),
		Transfer: DefaultFetchTransferOptions(),
	}
}

// PrefetchResult reports the completed, skipped, failed, and unattempted
// remotes of a [Prefetch] operation.
type PrefetchResult struct {
	BundleBootstrap    *BundleBootstrapCompositionResult
	CompletedRemotes   []string
	SkippedRemotes     []string
	FailedRemote       string
	UnattemptedRemotes []string
	RemoteResults      map[string]FetchResult
}

// Prefetch fetches each non-skipped remote in supplied order into
// `refs/prefetch/...` with pruning enabled and tag following, remote-HEAD
// updates, and `FETCH_HEAD` publication disabled.
func Prefetch(ctx context.Context, opts PrefetchOptions) (PrefetchResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in Prefetch is misuse")
	}
	res := PrefetchResult{
		RemoteResults: make(map[string]FetchResult, len(opts.Remotes)),
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		for _, r := range opts.Remotes {
			res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
		}
		return res, newInvalidPlanError(refspec.ModeFetch, "Prefetch", "", "", "typed-nil pattern.PathPatternParserFunc", nil)
	}

	// Preflight format & fetch-spec validation BEFORE ctx.Err or bundle bootstrap!
	var resolvedFmt object.Format
	if opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok && f.Format().Valid() {
			resolvedFmt = f.Format()
		}
	}
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			for _, r := range opts.Remotes {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
			}
			return res, newInvalidPlanError(refspec.ModeFetch, "Prefetch", "", "", "unknown object format", nil)
		}
		if resolvedFmt.Valid() && opts.Format != resolvedFmt {
			for _, r := range opts.Remotes {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
			}
			return res, &object.FormatMismatchError{Expected: resolvedFmt, Actual: opts.Format}
		}
		resolvedFmt = opts.Format
	}
	if opts.Persister != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Persister); ok && f.Format().Valid() {
			if resolvedFmt.Valid() && f.Format() != resolvedFmt {
				for _, r := range opts.Remotes {
					res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
				}
				return res, &object.FormatMismatchError{Expected: resolvedFmt, Actual: f.Format()}
			}
			resolvedFmt = f.Format()
		}
	}
	if opts.Publisher != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Publisher); ok && f.Format().Valid() {
			if resolvedFmt.Valid() && f.Format() != resolvedFmt {
				for _, r := range opts.Remotes {
					res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
				}
				return res, &object.FormatMismatchError{Expected: resolvedFmt, Actual: f.Format()}
			}
			resolvedFmt = f.Format()
		}
	}
	effFmt := cmp.Or(resolvedFmt, object.SHA1)

	rewrittenByIdx := make([][]refspec.Spec, len(opts.Remotes))
	for idx, rem := range opts.Remotes {
		if rem.SkipFetchAll {
			continue
		}
		if _, _, fErr := resolveEffectiveFilterSpec(opts.Transfer.Filter, opts.Transfer.FilterSpec, rem.Filter, rem.PartialCloneFilter); fErr != nil {
			res.FailedRemote = rem.Name
			for i, r := range opts.Remotes {
				if i != idx {
					res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
				}
			}
			return res, fErr
		}
		rewritten, rwErr := RewritePrefetchSpecs(rem.FetchSpecs, effFmt)
		if rwErr != nil {
			res.FailedRemote = rem.Name
			for i, r := range opts.Remotes {
				if i != idx {
					res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
				}
			}
			return res, rwErr
		}
		rewrittenByIdx[idx] = rewritten
	}

	if err := ctx.Err(); err != nil {
		for _, r := range opts.Remotes {
			res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
		}
		return res, err
	}

	var installedTips []transport.NamedTip
	if bootCfg, ok := opts.BundleBootstrap.Get(); ok && bootCfg.URI != "" {
		compRes, bErr := executeBundleBootstrapPhases(ctx, BundleBootstrapExecutionOptions{
			Format:            opts.Format,
			Bootstrap:         bootCfg,
			Objects:           opts.Objects,
			Persister:         opts.Persister,
			Publisher:         opts.Publisher,
			Shallow:           opts.Shallow,
			Promisor:          opts.Promisor,
			LocalReferences:   opts.LocalReferences,
			Updater:           opts.Updater,
			Validator:         opts.Validator,
			EnableObjectCheck: opts.Transfer.EnableObjectCheck,
			ObjectCheck:       opts.Transfer.ObjectCheck,
			Committer:         opts.Committer,
			Events:            opts.Events,
		}, true)
		res.BundleBootstrap = &compRes
		if bErr != nil {
			for _, r := range opts.Remotes {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, r.Name)
			}
			return res, bErr
		}
		installedTips = slices.Clone(compRes.InstalledTips)
	}

	for idx, rem := range opts.Remotes {
		if err := ctx.Err(); err != nil {
			for _, rest := range opts.Remotes[idx:] {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, rest.Name)
			}
			if res.BundleBootstrap != nil && len(res.BundleBootstrap.Steps) >= 4 {
				res.BundleBootstrap.Steps[3] = BundleFetchStep{
					Phase:  "remote-fetch",
					State:  BundleStepFailed,
					Reason: err.Error(),
					Cause:  err,
				}
			}
			return res, err
		}
		if rem.SkipFetchAll {
			res.SkippedRemotes = append(res.SkippedRemotes, rem.Name)
			continue
		}
		rewritten := rewrittenByIdx[idx]
		hasPositive := false
		for _, s := range rewritten {
			if !s.Negative() {
				hasPositive = true
				break
			}
		}
		if !hasPositive {
			res.CompletedRemotes = append(res.CompletedRemotes, rem.Name)
			continue
		}

		remCopy := rem
		remCopy.FetchSpecs = rewritten
		remCopy.TagMode = settings.TagsNone
		remCopy.FollowRemoteHEAD = settings.FollowRemoteHeadNever
		remCopy.Prune = true
		remCopy.PruneTags = false

		var peer transport.Peer
		if opts.Peers != nil {
			peer = opts.Peers[rem.Name]
		}
		tr := opts.Transfer
		tr.NoIncludeTag = true

		rfOpts := FetchOptions{
			MappingPolicy:       MappingPolicyGit,
			Format:              opts.Format,
			Remote:              remCopy,
			Peer:                peer,
			Dial:                opts.Dial,
			Transfer:            tr,
			Objects:             opts.Objects,
			Persister:           opts.Persister,
			Publisher:           opts.Publisher,
			LocalReferences:     opts.LocalReferences,
			Updater:             opts.Updater,
			Validator:           opts.Validator,
			Shallow:             opts.Shallow,
			Promisor:            opts.Promisor,
			GraphAccelerator:    opts.GraphAccelerator,
			BlobResolver:        opts.BlobResolver,
			SparsePatternParser: opts.SparsePatternParser,
			GlobCompiler:        opts.GlobCompiler,
			TagMode:             TagOverrideNone,
			Prune:               true,
			Committer:           opts.Committer,
			Events:              opts.Events,
		}
		rfRes, rfErr := executeFetchWithExtraTips(ctx, rfOpts, slices.Clone(installedTips))
		res.RemoteResults[rem.Name] = rfRes
		if rfErr != nil {
			res.FailedRemote = rem.Name
			for _, rest := range opts.Remotes[idx+1:] {
				res.UnattemptedRemotes = append(res.UnattemptedRemotes, rest.Name)
			}
			if res.BundleBootstrap != nil && len(res.BundleBootstrap.Steps) >= 4 {
				res.BundleBootstrap.Steps[3] = BundleFetchStep{
					Phase:  "remote-fetch",
					State:  BundleStepFailed,
					Reason: urlpolicy.RedactInlineURLs(rfErr.Error()),
					Cause:  rfErr,
				}
			}
			return res, rfErr
		}
		res.CompletedRemotes = append(res.CompletedRemotes, rem.Name)
	}
	if res.BundleBootstrap != nil && len(res.BundleBootstrap.Steps) >= 4 {
		res.BundleBootstrap.Steps[3] = BundleFetchStep{
			Phase: "remote-fetch",
			State: BundleStepApplied,
		}
	}
	return res, nil
}

// PromisorFetcherOptions configures [NewPromisorFetcher] using plain scalar and
// slice fields and single-source-of-truth capabilities paired with
// [DefaultPromisorFetcherOptions].
type PromisorFetcherOptions struct {
	Format              object.Format
	Objects             object.Reader
	Persister           object.Persister
	Publisher           pack.IndexedPackPublisher
	Promisor            promisor.Persister
	GraphAccelerator    revision.GraphAccelerator
	BlobResolver        revision.BlobExpressionResolver
	SparsePatternParser pattern.PathPatternParser
	AcceptedRemotes     []Remote
	ConfiguredRemotes   []Remote
	Peers               map[string]transport.Peer
	Dial                transport.DialOptions
	Transfer            FetchTransferOptions
	Events              transport.EventSink
}

// DefaultPromisorFetcherOptions returns standard [PromisorFetcherOptions]
// (`NegotiationNoop` and `Filter: revision.FilterBlobNone()` so on-miss tree
// retrieval in treeless clones never pulls non-requested blobs).
func DefaultPromisorFetcherOptions() PromisorFetcherOptions {
	tr := DefaultFetchTransferOptions()
	tr.Negotiator = transport.NegotiationNoop
	tr.Filter = revision.FilterBlobNone()
	return PromisorFetcherOptions{
		Dial:     transport.DefaultDialOptions(),
		Transfer: tr,
	}
}

// NewPromisorFetcher constructs a [promisor.Fetcher] that tries remotes
// accepted in the current exchange first in supplied order, then remaining
// configured promisor remotes in supplied order, asking each for all IDs still
// missing locally and failing with [*transport.FetchIncompleteError] if any
// requested ID remains unavailable.
func NewPromisorFetcher(opts PromisorFetcherOptions) promisor.Fetcher {
	return promisor.FetcherFunc(func(ctx context.Context, ids ...object.ID) error {
		if ctx == nil {
			panic("remote: nil context.Context in NewPromisorFetcher is misuse")
		}
		if len(ids) == 0 {
			return ctx.Err()
		}
		noFetchCtx := promisor.WithoutFetch(ctx)
		remaining := object.NormalizeIDSet(ids)
		filterMissing := func(cands []object.ID) ([]object.ID, error) {
			var stillMissing []object.ID
			for _, id := range cands {
				held, err := hasInReader(noFetchCtx, opts.Objects, id)
				if err != nil {
					return nil, err
				}
				if !held {
					stillMissing = append(stillMissing, id)
				}
			}
			return stillMissing, nil
		}

		var err error
		remaining, err = filterMissing(remaining)
		if err != nil || len(remaining) == 0 {
			return err
		}

		acceptedNames := make(map[string]bool, len(opts.AcceptedRemotes))
		var orderedRemotes []Remote
		for _, r := range opts.AcceptedRemotes {
			if r.Name != "" {
				acceptedNames[r.Name] = true
			}
			orderedRemotes = append(orderedRemotes, r)
		}
		for _, r := range opts.ConfiguredRemotes {
			if r.Name != "" && acceptedNames[r.Name] {
				continue
			}
			orderedRemotes = append(orderedRemotes, r)
		}

		var lastErr error
		tr := opts.Transfer
		for _, rem := range orderedRemotes {
			if len(remaining) == 0 {
				break
			}
			effFilterSpec, _, fltErr := resolveEffectiveFilterSpec(tr.Filter, tr.FilterSpec, rem.Filter, rem.PartialCloneFilter)
			if fltErr != nil {
				return fltErr
			}
			fOpts := transport.FetchOptions{
				Format:               opts.Format,
				Objects:              opts.Objects,
				Persister:            opts.Persister,
				Publisher:            opts.Publisher,
				QuarantineOpener:     tr.QuarantineOpener,
				Promisor:             opts.Promisor,
				GraphAccelerator:     opts.GraphAccelerator,
				BlobResolver:         opts.BlobResolver,
				SparsePatternParser:  opts.SparsePatternParser,
				WantIDs:              slices.Clone(remaining),
				FilterSpec:           effFilterSpec,
				Refetch:              true,
				FromPromisor:         true,
				PromisorRemoteName:   rem.Name,
				TagFollowing:         transport.FetchTagsNone,
				Negotiator:           tr.Negotiator,
				MaxUnproductiveHaves: tr.MaxUnproductiveHaves,
				ServerOptions:        slices.Clone(tr.ServerOptions),
				NoProgress:           tr.NoProgress,
				ThinPack:             tr.ThinPack,
				OFSDelta:             tr.OFSDelta,
				KeepPack:             tr.KeepPack,
				UnpackLimit:          tr.UnpackLimit,
				EnableObjectCheck:    tr.EnableObjectCheck,
				ObjectCheck:          tr.ObjectCheck,
				MaxPackBytes:         tr.MaxPackBytes,
				MaxWholeObjectBytes:  tr.MaxWholeObjectBytes,
				MaxDeltaResultBytes:  tr.MaxDeltaResultBytes,
				MaxDeltaChainDepth:   tr.MaxDeltaChainDepth,
				MaxWorkspaceBytes:    tr.MaxWorkspaceBytes,
				Wire:                 tr.Wire,
				Events:               opts.Events,
			}
			if len(fOpts.ServerOptions) == 0 && len(rem.ServerOptions) > 0 {
				fOpts.ServerOptions = slices.Clone(rem.ServerOptions)
			}

			runPromisorFetch := func(fo transport.FetchOptions) (bool, error) {
				var peer transport.Peer
				if opts.Peers != nil && rem.Name != "" {
					peer = opts.Peers[rem.Name]
				}
				if peer != nil {
					_, fErr := peer.Fetch(ctx, fo)
					return true, fErr
				}
				if len(rem.FetchURLs) > 0 {
					dOpts := opts.Dial
					if dOpts.Origin.Kind == "" && rem.Origin.Kind != "" {
						dOpts.Origin = rem.Origin
					}
					if dOpts.Events == nil {
						dOpts.Events = opts.Events
					}
					_, fErr := transport.Fetch(ctx, rem.FetchURLs[0], dOpts, fo)
					return true, fErr
				}
				return false, nil
			}

			ran, fErr := runPromisorFetch(fOpts)
			if !ran {
				continue
			}
			lastErr = fErr
			if ctx.Err() != nil {
				return ctx.Err()
			}
			remaining, err = filterMissing(remaining)
			if err != nil {
				return err
			}
		}

		if len(remaining) > 0 {
			return &transport.FetchIncompleteError{
				Phase:        "promisor-fetch",
				MissingWants: remaining,
				Reason:       "could not fetch promised objects from promisor remote",
				Cause:        lastErr,
			}
		}
		return nil
	})
}
