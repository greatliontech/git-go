package repo

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
)

func parsePushDefaultMode(raw string) (settings.PushDefaultMode, bool) {
	switch raw {
	case "nothing":
		return settings.PushDefaultNothing, true
	case "matching":
		return settings.PushDefaultMatching, true
	case "simple":
		return settings.PushDefaultSimple, true
	case "upstream", "tracking":
		return settings.PushDefaultUpstream, true
	case "current":
		return settings.PushDefaultCurrent, true
	default:
		return 0, false
	}
}

// TranslateTrackingOptions configures [TranslateTracking].
//
// Zero-value Format defaults to [object.SHA1]; call
// [DefaultTranslateTrackingOptions] for explicit defaults.
type TranslateTrackingOptions struct {
	// References optionally supplies local reference lookup used solely when
	// `branch.<name>.remote` is `"."` and `branch.<name>.merge` does not match
	// any fetch refspec configured for `"."`, expanding an unambiguous
	// shorthand target via six-rule reference lookup.
	References reference.Reader
	// Format selects the repository hash format used to recognize full-length
	// hexadecimal object IDs in fetch and negative refspecs (defaulting to
	// [object.SHA1] when [object.FormatUnset]).
	Format object.Format
}

// DefaultTranslateTrackingOptions returns [TranslateTrackingOptions] with
// Format set to [object.SHA1].
func DefaultTranslateTrackingOptions() TranslateTrackingOptions {
	return TranslateTrackingOptions{
		Format: object.SHA1,
	}
}

type remoteState struct {
	name       string
	configured bool
	mirror     bool
	urls       []string
	pushURLs   []string
	fetch      []refspec.Spec
	push       []refspec.Spec
}

func (r remoteState) effectivePushURLs() []string {
	if len(r.pushURLs) > 0 {
		return r.pushURLs
	}
	return r.urls
}

func (r remoteState) hasEffectivePushURL(target string) bool {
	return slices.Contains(r.effectivePushURLs(), target)
}

type branchState struct {
	remote        string
	hasRemote     bool
	pushRemote    string
	hasPushRemote bool
	merges        []string
	upstream      reference.Name
}

// TrackingConfig holds immutable branch-tracking and push-tracking rules
// translated from a [config.View].
//
// *TrackingConfig implements [revision.TrackingSource] and is safe for
// concurrent calls across goroutines.
type TrackingConfig struct {
	pushDefault          settings.PushDefaultMode
	pushDefaultRemote    string
	hasPushDefaultRemote bool
	configuredBranches   []string
	branches             map[string]branchState
	configuredRemotes    []remoteState
	remotesByName        map[string]remoteState
	rewrites             []config.URLRewriteRule
	pushRewrites         []config.URLRewriteRule
}

var _ revision.TrackingSource = (*TrackingConfig)(nil)

// TranslateBranchTracking translates branch, remote, push, and URL rewrite
// settings from view using [context.Background] and
// [DefaultTranslateTrackingOptions].
func TranslateBranchTracking(view *config.View) (*TrackingConfig, error) {
	return TranslateTracking(context.Background(), view, DefaultTranslateTrackingOptions())
}

// TranslateTracking translates `branch.<name>.remote`, `branch.<name>.merge`,
// `branch.<name>.pushRemote`, `remote.pushDefault`, `push.default`,
// `remote.<name>.fetch`, `remote.<name>.push`, `remote.<name>.mirror`,
// `remote.<name>.url`, `remote.<name>.pushurl`, `url.<base>.insteadOf`, and
// `url.<base>.pushInsteadOf` from view into an immutable [*TrackingConfig]
// implementing [revision.TrackingSource].
func TranslateTracking(
	ctx context.Context,
	view *config.View,
	opts TranslateTrackingOptions,
) (*TrackingConfig, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in TranslateTracking is misuse")
	}
	format := opts.Format
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return nil, &object.InvalidIDError{Format: opts.Format}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	out := &TrackingConfig{
		pushDefault: settings.PushDefaultSimple,
	}
	if view == nil {
		return out, nil
	}

	branches := make(map[string]*branchState)
	remoteIndexByName := make(map[string]int)

	getOrCreateBranch := func(name string) *branchState {
		b, ok := branches[name]
		if !ok {
			b = &branchState{}
			branches[name] = b
		}
		return b
	}
	getOrCreateRemote := func(name string) *remoteState {
		idx, ok := remoteIndexByName[name]
		if !ok {
			idx = len(out.configuredRemotes)
			remoteIndexByName[name] = idx
			out.configuredRemotes = append(out.configuredRemotes, remoteState{
				name:       name,
				configured: true,
			})
		}
		return &out.configuredRemotes[idx]
	}

	entries, _ := view.Entries()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch entry.Key.Section() {
		case "branch":
			if !entry.Key.HasSubsection() {
				continue
			}
			bName := entry.Key.Subsection()
			if bName == "" {
				return nil, &config.ConversionError{
					Key:       entry.Key,
					Type:      "branch",
					Value:     entry.Value,
					Valueless: entry.Valueless,
					Origin:    entry.Origin,
					Detail:    "empty branch subsection in configuration",
				}
			}
			b := getOrCreateBranch(bName)
			switch entry.Key.Name() {
			case "remote":
				val, err := entry.StringValue()
				if err != nil {
					return nil, err
				}
				b.remote = val
				b.hasRemote = true
			case "pushremote":
				val, err := entry.StringValue()
				if err != nil {
					return nil, err
				}
				b.pushRemote = val
				b.hasPushRemote = true
			case "merge":
				val, err := entry.StringValue()
				if err != nil {
					return nil, err
				}
				b.merges = append(b.merges, val)
			}

		case "push":
			if entry.Key.HasSubsection() || entry.Key.Name() != "default" {
				continue
			}
			val, err := entry.StringValue()
			if err != nil {
				return nil, err
			}
			mode, ok := parsePushDefaultMode(val)
			if !ok {
				return nil, &config.ConversionError{
					Key:    entry.Key,
					Type:   "push.default",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("invalid push.default value %q (want nothing, matching, simple, upstream, tracking, or current)", val),
				}
			}
			out.pushDefault = mode

		case "url":
			if !entry.Key.HasSubsection() {
				continue
			}
			switch entry.Key.Name() {
			case "insteadof", "pushinsteadof":
				if _, err := entry.StringValue(); err != nil {
					return nil, err
				}
			}

		case "remote":
			if !entry.Key.HasSubsection() {
				if entry.Key.Name() == "pushdefault" {
					val, err := entry.StringValue()
					if err != nil {
						return nil, err
					}
					out.pushDefaultRemote = val
					out.hasPushDefaultRemote = true
				}
				continue
			}
			rName := entry.Key.Subsection()
			if rName == "" || rName[0] == '/' {
				continue
			}
			rem := getOrCreateRemote(rName)
			switch entry.Key.Name() {
			case "mirror":
				b, err := entry.Bool()
				if err != nil {
					return nil, err
				}
				rem.mirror = b
			case "url":
				val, err := entry.StringValue()
				if err != nil {
					return nil, err
				}
				rem.urls = addRemoteURL(rem.urls, val)
			case "pushurl":
				val, err := entry.StringValue()
				if err != nil {
					return nil, err
				}
				rem.pushURLs = addRemoteURL(rem.pushURLs, val)
			case "fetch":
				val, err := entry.StringValue()
				if err != nil {
					return nil, err
				}
				spec, pErr := refspec.Parse(val, refspec.ModeFetch, format)
				if pErr != nil {
					return nil, &config.ConversionError{
						Key:    entry.Key,
						Type:   "remote.fetch",
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: fmt.Sprintf("invalid fetch refspec %q", val),
						Err:    pErr,
					}
				}
				rem.fetch = append(rem.fetch, spec)
			case "push":
				val, err := entry.StringValue()
				if err != nil {
					return nil, err
				}
				spec, pErr := refspec.Parse(val, refspec.ModePush, format)
				if pErr != nil {
					return nil, &config.ConversionError{
						Key:    entry.Key,
						Type:   "remote.push",
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: fmt.Sprintf("invalid push refspec %q", val),
						Err:    pErr,
					}
				}
				rem.push = append(rem.push, spec)
			}
		}
	}

	var rwErr error
	out.rewrites, out.pushRewrites, rwErr = config.TranslateURLRewrites(*view)
	if rwErr != nil {
		return nil, rwErr
	}
	out.rewriteConfiguredURLs()

	if len(out.configuredRemotes) > 0 {
		out.remotesByName = make(map[string]remoteState, len(out.configuredRemotes))
		for _, r := range out.configuredRemotes {
			out.remotesByName[r.name] = r
		}
	}

	if len(branches) > 0 {
		out.configuredBranches = make([]string, 0, len(branches))
		for name := range branches {
			out.configuredBranches = append(out.configuredBranches, name)
		}
		slices.Sort(out.configuredBranches)

		out.branches = make(map[string]branchState, len(branches))
		for _, name := range out.configuredBranches {
			b := branches[name]
			upstream, err := out.resolveUpstream(ctx, b, opts.References)
			if err != nil {
				return nil, err
			}
			b.upstream = upstream
			out.branches[name] = *b
		}
	}

	return out, nil
}

// PushDefault returns the effective `push.default` mode (defaulting to
// [settings.PushDefaultSimple] when unset).
func (c *TrackingConfig) PushDefault() settings.PushDefaultMode {
	if c == nil {
		return settings.PushDefaultSimple
	}
	return c.pushDefault
}

// ConfiguredBranches returns a sorted copy of distinct short branch names that
// appeared in `branch.<name>.*` configuration entries.
func (c *TrackingConfig) ConfiguredBranches() []string {
	if c == nil || len(c.configuredBranches) == 0 {
		return nil
	}
	return slices.Clone(c.configuredBranches)
}

// LookupBranchTracking resolves the upstream and push tracking reference names
// for branch.
func (c *TrackingConfig) LookupBranchTracking(branch string) (revision.BranchTracking, bool) {
	if c == nil || branch == "" {
		return revision.BranchTracking{}, false
	}
	var bt revision.BranchTracking
	b, isConfigured := c.branches[branch]
	if isConfigured {
		bt.Upstream = b.upstream
	}
	bt.Push = c.resolvePush(branch, b, isConfigured, bt.Upstream)
	if bt.Upstream.IsZero() && bt.Push.IsZero() {
		return revision.BranchTracking{}, false
	}
	return bt, true
}

// ExportMap materializes a [revision.TrackingMap] over the union of
// [TrackingConfig.ConfiguredBranches] and branches, recording every branch
// whose [TrackingConfig.LookupBranchTracking] yields a non-zero Upstream or
// Push reference.
func (c *TrackingConfig) ExportMap(branches ...string) revision.TrackingMap {
	out := make(revision.TrackingMap)
	if c == nil {
		return out
	}
	seen := make(map[string]struct{}, len(c.configuredBranches)+len(branches))
	for _, b := range c.configuredBranches {
		seen[b] = struct{}{}
		if bt, ok := c.LookupBranchTracking(b); ok {
			out[b] = bt
		}
	}
	for _, b := range branches {
		if _, dup := seen[b]; dup {
			continue
		}
		seen[b] = struct{}{}
		if bt, ok := c.LookupBranchTracking(b); ok {
			out[b] = bt
		}
	}
	return out
}

func (c *TrackingConfig) rewriteConfiguredURLs() {
	for i := range c.configuredRemotes {
		rem := &c.configuredRemotes[i]
		for j, pu := range rem.pushURLs {
			if alias, _, ok := config.RewriteURL(pu, c.rewrites); ok {
				rem.pushURLs[j] = alias
			}
		}
		addPushAliases := len(rem.pushURLs) == 0
		for j, u := range rem.urls {
			if addPushAliases {
				if pushAlias, _, ok := config.RewriteURL(u, c.pushRewrites); ok {
					rem.pushURLs = addRemoteURL(rem.pushURLs, pushAlias)
				}
			}
			if alias, _, ok := config.RewriteURL(u, c.rewrites); ok {
				rem.urls[j] = alias
			}
		}
	}
}

func (c *TrackingConfig) lookupRemote(name string) (remoteState, bool) {
	if rem, exists := c.remotesByName[name]; exists {
		if len(rem.urls) > 0 {
			return rem, true
		}
		copyRem := rem
		c.applyURLAlias(&copyRem, name)
		if len(copyRem.urls) == 0 {
			return remoteState{}, false
		}
		return copyRem, true
	}
	r := remoteState{name: name}
	c.applyURLAlias(&r, name)
	if len(r.urls) == 0 {
		return remoteState{}, false
	}
	return r, true
}

func (c *TrackingConfig) applyURLAlias(r *remoteState, rawURL string) {
	if alias, _, ok := config.RewriteURL(rawURL, c.rewrites); ok {
		r.urls = addRemoteURL(r.urls, alias)
	} else {
		r.urls = addRemoteURL(r.urls, rawURL)
	}
	if pushAlias, _, ok := config.RewriteURL(rawURL, c.pushRewrites); ok {
		r.pushURLs = addRemoteURL(r.pushURLs, pushAlias)
	}
}

func (c *TrackingConfig) resolveUpstream(
	ctx context.Context,
	b *branchState,
	refs reference.Reader,
) (reference.Name, error) {
	if !b.hasRemote || b.remote == "" || len(b.merges) == 0 {
		return reference.Name{}, nil
	}
	merge0 := b.merges[0]
	if rem, ok := c.lookupRemote(b.remote); ok {
		if dst, matched := refspec.QueryDestination(rem.fetch, merge0); matched {
			if dst == "" {
				return reference.Name{}, nil
			}
			name, err := reference.NewName(dst)
			if err != nil {
				return reference.Name{}, nil
			}
			return name, nil
		}
	}
	if b.remote != "." {
		return reference.Name{}, nil
	}

	target := merge0
	if refs != nil {
		expanded, count, err := expandLocalMergeRef(ctx, refs, merge0)
		if err != nil {
			return reference.Name{}, err
		}
		if count == 1 {
			target = expanded.String()
		}
	}
	name, err := reference.NewName(target)
	if err != nil {
		return reference.Name{}, nil
	}
	return name, nil
}

func expandLocalMergeRef(
	ctx context.Context,
	refs reference.Reader,
	spelling string,
) (reference.Name, int, error) {
	candidates := refspec.DWIMCandidates(spelling)
	var first reference.Name
	count := 0
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return reference.Name{}, 0, err
		}
		if !refpolicy.IsValidRefName(cand) {
			continue
		}
		candName, err := reference.NewName(cand)
		if err != nil {
			continue
		}
		res, err := reference.Resolve(ctx, refs, candName)
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) ||
				errors.Is(err, reference.ErrInvalidName) ||
				errors.Is(err, reference.ErrUnresolvable) {
				continue
			}
			return reference.Name{}, 0, err
		}
		if res.Unborn || !res.ID.IsSet() {
			continue
		}
		if count == 0 {
			first = res.Name
		}
		count++
	}
	return first, count, nil
}

func (c *TrackingConfig) pushRemoteNameForBranch(b branchState, isConfigured bool) string {
	if isConfigured && b.hasPushRemote {
		return b.pushRemote
	}
	if c.hasPushDefaultRemote {
		return c.pushDefaultRemote
	}
	if isConfigured && b.hasRemote {
		return b.remote
	}
	if len(c.configuredRemotes) == 1 {
		return c.configuredRemotes[0].name
	}
	return "origin"
}

func (c *TrackingConfig) resolvePushTrackingRemote(rem remoteState) remoteState {
	if rem.configured {
		return rem
	}
	pushURLs := rem.effectivePushURLs()
	if len(pushURLs) != 1 {
		return rem
	}
	checkURL := pushURLs[0]
	var matched *remoteState
	for i := range c.configuredRemotes {
		cand := &c.configuredRemotes[i]
		if !cand.hasEffectivePushURL(checkURL) {
			continue
		}
		if matched != nil {
			return rem
		}
		matched = cand
	}
	if matched != nil {
		return *matched
	}
	return rem
}

func (c *TrackingConfig) trackingForPushDest(trackingRemote remoteState, ref string) reference.Name {
	trk, ok := applyPositiveRefspecs(trackingRemote.fetch, ref)
	if !ok {
		return reference.Name{}
	}
	name, err := reference.NewName(trk)
	if err != nil {
		return reference.Name{}
	}
	return name
}

func (c *TrackingConfig) resolvePush(
	branch string,
	b branchState,
	isConfigured bool,
	upstream reference.Name,
) reference.Name {
	branchRef := "refs/heads/" + branch
	pushRemoteName := c.pushRemoteNameForBranch(b, isConfigured)
	pushRemote, ok := c.lookupRemote(pushRemoteName)
	if !ok {
		return reference.Name{}
	}
	trackingRemote := c.resolvePushTrackingRemote(pushRemote)

	if len(pushRemote.push) > 0 {
		dst, ok := applyPositiveRefspecs(pushRemote.push, branchRef)
		if !ok {
			return reference.Name{}
		}
		return c.trackingForPushDest(trackingRemote, dst)
	}

	if pushRemote.mirror {
		return c.trackingForPushDest(trackingRemote, branchRef)
	}

	switch c.pushDefault {
	case settings.PushDefaultNothing:
		return reference.Name{}
	case settings.PushDefaultMatching, settings.PushDefaultCurrent:
		return c.trackingForPushDest(trackingRemote, branchRef)
	case settings.PushDefaultUpstream:
		return upstream
	default:
		// PushDefaultSimple requires Upstream to exist and equal the
		// current-branch tracking destination on the push remote.
		if upstream.IsZero() {
			return reference.Name{}
		}
		cur := c.trackingForPushDest(trackingRemote, branchRef)
		if cur.IsZero() || cur != upstream {
			return reference.Name{}
		}
		return cur
	}
}

func addRemoteURL(urls []string, raw string) []string {
	if raw == "" {
		return nil
	}
	return append(urls, raw)
}

func applyPositiveRefspecs(specs []refspec.Spec, name string) (string, bool) {
	dst, matched := refspec.QueryDestination(specs, name)
	if !matched || dst == "" {
		return "", false
	}
	return dst, true
}
