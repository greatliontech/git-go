package refs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
)

// ListNamespace selects the default reference namespace and configuration sort
// key (`branch.sort` vs `tag.sort`) for [ListReferences].
type ListNamespace uint8

const (
	// ListNamespaceAll lists across `"refs/"` (or explicit `Prefixes`) with
	// ascending `refname` default sort.
	ListNamespaceAll ListNamespace = iota
	// ListNamespaceBranches lists `"refs/heads/"` with `branch.sort` fallback.
	ListNamespaceBranches
	// ListNamespaceRemoteBranches lists `"refs/remotes/"` with `branch.sort` fallback.
	ListNamespaceRemoteBranches
	// ListNamespaceAllBranches lists `"refs/heads/"` and `"refs/remotes/"` with
	// `branch.sort` fallback.
	ListNamespaceAllBranches
	// ListNamespaceTags lists `"refs/tags/"` with `tag.sort` fallback.
	ListNamespaceTags
)

// Valid reports whether n is a defined [ListNamespace].
func (n ListNamespace) Valid() bool {
	return n <= ListNamespaceTags
}

// String returns the canonical name of n.
func (n ListNamespace) String() string {
	switch n {
	case ListNamespaceAll:
		return "all"
	case ListNamespaceBranches:
		return "branches"
	case ListNamespaceRemoteBranches:
		return "remote-branches"
	case ListNamespaceAllBranches:
		return "all-branches"
	case ListNamespaceTags:
		return "tags"
	default:
		return fmt.Sprintf("ListNamespace(%d)", uint8(n))
	}
}

// ListReferencesOptions configures [ListReferences].
type ListReferencesOptions struct {
	Namespace           ListNamespace
	Prefixes            []string
	IncludeHEAD         bool
	Patterns            []string
	Matchers            []pattern.Matcher
	ExcludePatterns     []string
	ExcludeMatchers     []pattern.Matcher
	MatchAsPath         bool
	IgnoreCase          bool
	Contains            []string
	ContainsIDs         []object.ID
	NoContains          []string
	NoContainsIDs       []object.ID
	MergedInto          []string
	MergedIntoIDs       []object.ID
	NoMergedInto        []string
	NoMergedIntoIDs     []object.ID
	PointsAt            []string
	PointsAtIDs         []object.ID
	ForkedFrom          []string
	ForkedFromRefs      []reference.Name
	ForkedFromMatchers  []pattern.Matcher
	SortBy              []settings.SortKey
	VersionSortSuffixes []string
	IncludeMetadata     bool
	IncludeUpstream     bool
	IncludeAheadBehind  bool
	GlobCompiler        pattern.GlobCompiler
	DateParser          revparse.DateParser
	Events              EventSink
}

// DefaultListReferencesOptions returns default [ListReferencesOptions].
func DefaultListReferencesOptions() ListReferencesOptions {
	return ListReferencesOptions{}
}

// UpstreamMetadata describes configured tracking state for a local branch in
// [ReferenceRecord].
type UpstreamMetadata struct {
	Remote    string
	MergeRefs []string
	Rebase    string
	Upstream  reference.Name
	Gone      bool
	Ahead     int
	Behind    int
}

// ReferenceRecord holds structured metadata for one selected reference in
// [ListReferences].
type ReferenceRecord struct {
	Name           reference.Name
	ShortName      string
	SymbolicTarget reference.Name
	TargetID       object.ID
	ObjectKind     object.Kind
	ObjectSize     uint64
	PeeledID       object.ID
	PeeledKind     object.Kind
	CheckedOutIn   []string
	Current        bool
	Upstream       *UpstreamMetadata
	Author         *object.Identity
	Committer      *object.Identity
	Tagger         *object.Identity
	Subject        string
	Body           string
}

// ListReferencesResult holds the ordered [ReferenceRecord]s returned by
// [ListReferences].
type ListReferencesResult struct {
	Records []ReferenceRecord
	Notices []string
}

func resolveCommitListSpecs(
	ctx context.Context,
	target Target,
	optionName string,
	specs []string,
	ids []object.ID,
	dateParser revparse.DateParser,
) ([]object.Commit, error) {
	if len(specs) == 0 && len(ids) == 0 {
		return nil, nil
	}
	out := make([]object.Commit, 0, len(specs)+len(ids))
	for _, id := range ids {
		resolvedID, _, _, _, err := resolveBranchOrCommitStart(ctx, target, "ListReferences", "", reference.Name{}, id, dateParser, false)
		if err != nil {
			var pre *PreconditionFailedError
			if errors.As(err, &pre) {
				pre.Check = optionName
			}
			return nil, err
		}
		c, cErr := peelIDToCommit(ctx, target.Objects(), resolvedID)
		if cErr != nil {
			return nil, cErr
		}
		out = append(out, c)
	}
	for _, sp := range specs {
		id, _, _, _, err := resolveBranchOrCommitStart(ctx, target, "ListReferences", sp, reference.Name{}, object.ID{}, dateParser, false)
		if err != nil {
			var pre *PreconditionFailedError
			if errors.As(err, &pre) {
				pre.Check = optionName
			}
			return nil, err
		}
		c, cErr := peelIDToCommit(ctx, target.Objects(), id)
		if cErr != nil {
			return nil, cErr
		}
		out = append(out, c)
	}
	return out, nil
}

func resolveObjectIDSpecs(
	ctx context.Context,
	target Target,
	specs []string,
	ids []object.ID,
	dateParser revparse.DateParser,
) (map[object.ID]bool, error) {
	if len(specs) == 0 && len(ids) == 0 {
		return nil, nil
	}
	out := make(map[object.ID]bool, len(specs)+len(ids))
	for _, id := range ids {
		if !id.IsSet() {
			return nil, &InvalidOptionsError{
				Operation: "ListReferences",
				Option:    "PointsAtIDs",
				Reason:    "PointsAtIDs must not contain zero object.ID",
			}
		}
		if id.Format() != target.Format() {
			return nil, &object.FormatMismatchError{
				Expected: target.Format(),
				Actual:   id.Format(),
			}
		}
		if _, err := target.Objects().Object(ctx, id); err != nil {
			return nil, &PreconditionFailedError{
				Operation: "ListReferences",
				Check:     "points-at",
				Subject:   id.String(),
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		out[id] = true
		if peeled, pErr := peelIDToNonTag(ctx, target.Objects(), id); pErr == nil {
			out[peeled.ID()] = true
		}
	}
	rOpts := revparse.DefaultResolveOptions()
	rOpts.History = target.historySource()
	rOpts.Tracking = target.Tracking()
	rOpts.DateParser = dateParser
	headName := target.headRefName()
	aliasedRefs := target.aliasedRefs()
	for _, sp := range specs {
		if sp == "" || sp == headName.String() {
			res, rErr := reference.Resolve(ctx, target.References(), headName)
			if rErr != nil {
				return nil, &PreconditionFailedError{
					Operation: "ListReferences",
					Check:     "points-at",
					Subject:   headName.String(),
					Reason:    rErr.Error(),
					Cause:     rErr,
				}
			}
			if res.Unborn || !res.ID.IsSet() {
				return nil, &PreconditionFailedError{
					Operation: "ListReferences",
					Check:     "points-at",
					Subject:   headName.String(),
					Reason:    fmt.Sprintf("%s is unborn", headName),
				}
			}
			if _, oErr := target.Objects().Object(ctx, res.ID); oErr != nil {
				return nil, &PreconditionFailedError{
					Operation: "ListReferences",
					Check:     "points-at",
					Subject:   res.ID.String(),
					Reason:    oErr.Error(),
					Cause:     oErr,
				}
			}
			out[res.ID] = true
			if peeled, pErr := peelIDToNonTag(ctx, target.Objects(), res.ID); pErr == nil {
				out[peeled.ID()] = true
			}
			continue
		}
		res, err := revparse.Resolve(ctx, target.Objects(), aliasedRefs, target.Format(), sp, rOpts)
		if err != nil {
			return nil, &PreconditionFailedError{
				Operation: "ListReferences",
				Check:     "points-at",
				Subject:   sp,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		if res.IsRange {
			return nil, &InvalidOptionsError{
				Operation: "ListReferences",
				Option:    "PointsAt",
				Value:     sp,
				Reason:    "PointsAt must resolve to a single object, not a range",
			}
		}
		out[res.Object.ID] = true
		if peeled, pErr := peelIDToNonTag(ctx, target.Objects(), res.Object.ID); pErr == nil {
			out[peeled.ID()] = true
		}
	}
	return out, nil
}

type compiledRefFilterRule struct {
	isMatcher bool
	matcher   pattern.Matcher
	literal   string
}

func compileListMatcher(glob pattern.GlobCompiler, pat string, pathname, caseFold bool) (pattern.Matcher, error) {
	if err := validateGlobCompiler("ListReferences", glob); err != nil {
		return nil, err
	}
	if glob != nil {
		m, err := glob.CompileGlob(pat, pattern.GlobOptions{Pathname: pathname, CaseFold: caseFold})
		if err != nil {
			return nil, &InvalidOptionsError{
				Operation: "ListReferences",
				Option:    "GlobCompiler",
				Value:     pat,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		if m == nil {
			return nil, &InvalidOptionsError{
				Operation: "ListReferences",
				Option:    "GlobCompiler",
				Value:     pat,
				Reason:    "GlobCompiler returned nil Matcher",
			}
		}
		if fn, ok := m.(pattern.Func); ok && fn == nil {
			return nil, &InvalidOptionsError{
				Operation: "ListReferences",
				Option:    "GlobCompiler",
				Value:     pat,
				Reason:    "GlobCompiler returned nil pattern.Func",
			}
		}
		return m, nil
	}
	return wildmatch.Compile(pat, wildmatch.Options{Pathname: pathname, CaseFold: caseFold}), nil
}

func compileRefFilterRules(rawPatterns []string, explicitMatchers []pattern.Matcher, matchAsPath, ignoreCase bool, glob pattern.GlobCompiler) ([]compiledRefFilterRule, error) {
	if len(rawPatterns) == 0 && len(explicitMatchers) == 0 {
		return nil, nil
	}
	rules := make([]compiledRefFilterRule, 0, len(rawPatterns)+len(explicitMatchers))
	for _, pat := range rawPatterns {
		if hasWildmatchChars(pat) {
			m, err := compileListMatcher(glob, pat, matchAsPath, ignoreCase)
			if err != nil {
				return nil, err
			}
			rules = append(rules, compiledRefFilterRule{isMatcher: true, matcher: m})
			continue
		}
		rules = append(rules, compiledRefFilterRule{literal: pat})
	}
	for _, m := range explicitMatchers {
		rules = append(rules, compiledRefFilterRule{isMatcher: true, matcher: m})
	}
	return rules, nil
}

func matchRefFilterRules(fullName, shortName string, ns ListNamespace, rules []compiledRefFilterRule, matchAsPath, ignoreCase bool) bool {
	if len(rules) == 0 {
		return true
	}
	cand := fullName
	if ns != ListNamespaceAll {
		cand = shortName
	}
	for _, r := range rules {
		if r.isMatcher {
			if r.matcher.Match(cand) || (cand != fullName && r.matcher.Match(fullName)) {
				return true
			}
			continue
		}
		pat := r.literal
		p := strings.TrimSuffix(pat, "/")
		if matchAsPath {
			if matchEqualCase(cand, p, ignoreCase) ||
				matchPrefixCase(cand, p+"/", ignoreCase) ||
				matchEqualCase(fullName, p, ignoreCase) ||
				matchPrefixCase(fullName, p+"/", ignoreCase) {
				return true
			}
		} else {
			if matchEqualCase(cand, pat, ignoreCase) || matchEqualCase(fullName, pat, ignoreCase) {
				return true
			}
		}
	}
	return false
}

func matchEqualCase(a, b string, fold bool) bool {
	if fold {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func matchPrefixCase(s, prefix string, fold bool) bool {
	if len(s) < len(prefix) {
		return false
	}
	if fold {
		return strings.EqualFold(s[:len(prefix)], prefix)
	}
	return strings.HasPrefix(s, prefix)
}

func shortDisplayRefName(full string) string {
	for _, pfx := range []string{"refs/heads/", "refs/remotes/", "refs/tags/"} {
		if after, ok := strings.CutPrefix(full, pfx); ok {
			return after
		}
	}
	return full
}

func readMessageString(ctx context.Context, cnt object.Content) (string, error) {
	rc, err := cnt.Open(ctx)
	if err != nil {
		return "", err
	}
	raw, rErr := io.ReadAll(rc)
	cErr := rc.Close()
	if joined := errors.Join(rErr, cErr); joined != nil {
		return "", joined
	}
	return string(raw), nil
}

func splitSubjectBody(raw string) (string, string) {
	trimmed := strings.TrimLeft(raw, "\r\n")
	nl := strings.IndexByte(trimmed, '\n')
	if nl < 0 {
		return strings.TrimRight(trimmed, "\r"), ""
	}
	subj := strings.TrimRight(trimmed[:nl], "\r")
	body := strings.TrimLeft(trimmed[nl+1:], "\r\n")
	return subj, body
}

// ListReferences enumerates, filters, enriches, and sorts repository references
// without modifying any repository state.
func ListReferences(ctx context.Context, target Target, opts ListReferencesOptions) (ListReferencesResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in ListReferences is misuse")
	}
	if err := target.validateRead("ListReferences"); err != nil {
		return ListReferencesResult{}, err
	}
	if !opts.Namespace.Valid() {
		return ListReferencesResult{}, &InvalidOptionsError{
			Operation: "ListReferences",
			Option:    "Namespace",
			Value:     opts.Namespace.String(),
			Reason:    "unknown ListNamespace",
		}
	}
	for _, sk := range opts.SortBy {
		if !sk.Field.Valid() {
			return ListReferencesResult{}, &InvalidOptionsError{
				Operation: "ListReferences",
				Option:    "SortBy",
				Value:     sk.Field.String(),
				Reason:    "unknown SortField",
			}
		}
	}
	if err := validateGlobCompiler("ListReferences", opts.GlobCompiler); err != nil {
		return ListReferencesResult{}, err
	}
	if err := validateMatcherSlice("ListReferences", "Matchers", opts.Matchers); err != nil {
		return ListReferencesResult{}, err
	}
	if err := validateMatcherSlice("ListReferences", "ExcludeMatchers", opts.ExcludeMatchers); err != nil {
		return ListReferencesResult{}, err
	}
	if err := validateUpstreamPatternInputs(
		"ListReferences",
		"ForkedFrom",
		"ForkedFromRefs",
		"ForkedFromMatchers",
		opts.ForkedFrom,
		opts.ForkedFromRefs,
		opts.ForkedFromMatchers,
		opts.GlobCompiler,
	); err != nil {
		return ListReferencesResult{}, err
	}
	includeRules, err := compileRefFilterRules(opts.Patterns, opts.Matchers, opts.MatchAsPath, opts.IgnoreCase, opts.GlobCompiler)
	if err != nil {
		return ListReferencesResult{}, err
	}
	excludeRules, err := compileRefFilterRules(opts.ExcludePatterns, opts.ExcludeMatchers, opts.MatchAsPath, opts.IgnoreCase, opts.GlobCompiler)
	if err != nil {
		return ListReferencesResult{}, err
	}
	for _, idCheck := range []struct {
		optName string
		ids     []object.ID
	}{
		{"ContainsIDs", opts.ContainsIDs},
		{"NoContainsIDs", opts.NoContainsIDs},
		{"MergedIntoIDs", opts.MergedIntoIDs},
		{"NoMergedIntoIDs", opts.NoMergedIntoIDs},
		{"PointsAtIDs", opts.PointsAtIDs},
	} {
		for _, id := range idCheck.ids {
			if !id.IsSet() {
				return ListReferencesResult{}, &InvalidOptionsError{
					Operation: "ListReferences",
					Option:    idCheck.optName,
					Reason:    idCheck.optName + " must not contain zero object.ID",
				}
			}
			if id.Format() != target.Format() {
				return ListReferencesResult{}, &object.FormatMismatchError{
					Expected: target.Format(),
					Actual:   id.Format(),
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return ListReferencesResult{}, err
	}

	var bs settings.BranchSettings
	if target.Config() != nil {
		var cErr error
		bs, cErr = target.Config().ReadBranchSettings(ctx)
		if cErr != nil {
			return ListReferencesResult{}, cErr
		}
	}

	sortKeys := make([]settings.SortKey, 0, len(opts.SortBy)+1)
	sortKeys = append(sortKeys, opts.SortBy...)
	if len(sortKeys) == 0 {
		var cfgKeys []settings.SortKey
		switch opts.Namespace {
		case ListNamespaceBranches, ListNamespaceRemoteBranches, ListNamespaceAllBranches:
			cfgKeys = bs.BranchSort
		case ListNamespaceTags:
			cfgKeys = bs.TagSort
		}
		for _, sk := range cfgKeys {
			if !sk.Field.Valid() {
				return ListReferencesResult{}, &InvalidOptionsError{
					Operation: "ListReferences",
					Option:    "Sort",
					Value:     sk.Field.String(),
					Reason:    "unsupported reference sort key",
				}
			}
			sortKeys = append(sortKeys, sk)
		}
	}
	if len(sortKeys) == 0 {
		sortKeys = []settings.SortKey{{Field: settings.SortFieldRefName}}
	}

	verSuffixes := opts.VersionSortSuffixes
	if len(verSuffixes) == 0 {
		verSuffixes = bs.VersionSortSuffixes
	}

	containsCommits, err := resolveCommitListSpecs(ctx, target, "contains", opts.Contains, opts.ContainsIDs, opts.DateParser)
	if err != nil {
		return ListReferencesResult{}, err
	}
	noContainsCommits, err := resolveCommitListSpecs(ctx, target, "no-contains", opts.NoContains, opts.NoContainsIDs, opts.DateParser)
	if err != nil {
		return ListReferencesResult{}, err
	}
	mergedCommits, err := resolveCommitListSpecs(ctx, target, "merged", opts.MergedInto, opts.MergedIntoIDs, opts.DateParser)
	if err != nil {
		return ListReferencesResult{}, err
	}
	noMergedCommits, err := resolveCommitListSpecs(ctx, target, "no-merged", opts.NoMergedInto, opts.NoMergedIntoIDs, opts.DateParser)
	if err != nil {
		return ListReferencesResult{}, err
	}
	pointsAtSet, err := resolveObjectIDSpecs(ctx, target, opts.PointsAt, opts.PointsAtIDs, opts.DateParser)
	if err != nil {
		return ListReferencesResult{}, err
	}
	var forkedPatterns []compiledUpstreamPattern
	if len(opts.ForkedFrom)+len(opts.ForkedFromRefs)+len(opts.ForkedFromMatchers) > 0 {
		forkedPatterns, err = compileUpstreamPatterns(
			ctx,
			target,
			"ListReferences",
			"ForkedFrom",
			"ForkedFromRefs",
			"ForkedFromMatchers",
			opts.ForkedFrom,
			opts.ForkedFromRefs,
			opts.ForkedFromMatchers,
			opts.GlobCompiler,
		)
		if err != nil {
			return ListReferencesResult{}, err
		}
	}

	needObjectData := opts.IncludeMetadata || len(pointsAtSet) > 0
	for _, sk := range sortKeys {
		switch sk.Field {
		case settings.SortFieldObjectSize, settings.SortFieldAuthorDate, settings.SortFieldCommitterDate, settings.SortFieldTaggerDate, settings.SortFieldCreatorDate:
			needObjectData = true
		}
	}
	needCommitFilter := len(containsCommits) > 0 || len(noContainsCommits) > 0 || len(mergedCommits) > 0 || len(noMergedCommits) > 0

	// Gather worktree attachments and current HEAD branch.
	checkedOutWorktrees := make(map[string][]string)
	var currentBranch reference.Name
	if headVal, lErr := target.References().Lookup(ctx, target.headRefName()); lErr == nil && headVal.IsSymbolic() {
		currentBranch = headVal.Target()
	}
	if hasWorktreeSource(target.Worktrees()) {
		atts, aErr := target.effectiveWorktreeAttachments(ctx)
		if aErr != nil {
			return ListReferencesResult{}, aErr
		}
		for _, att := range atts {
			if !att.Detached && !att.CheckedOutBranch.IsZero() {
				checkedOutWorktrees[att.CheckedOutBranch.String()] = append(
					checkedOutWorktrees[att.CheckedOutBranch.String()],
					att.WorktreeID,
				)
			}
		}
	}

	prefixes := opts.Prefixes
	if len(prefixes) == 0 {
		switch opts.Namespace {
		case ListNamespaceBranches:
			prefixes = []string{"refs/heads/"}
		case ListNamespaceRemoteBranches:
			prefixes = []string{"refs/remotes/"}
		case ListNamespaceAllBranches:
			prefixes = []string{"refs/heads/", "refs/remotes/"}
		case ListNamespaceTags:
			prefixes = []string{"refs/tags/"}
		default:
			prefixes = []string{"refs/"}
		}
	}

	var rawEntries []reference.Ref
	seenNames := make(map[string]bool)
	if opts.IncludeHEAD {
		headName := target.headRefName()
		if val, lErr := target.References().Lookup(ctx, headName); lErr == nil {
			rawEntries = append(rawEntries, reference.Ref{Name: headName.String(), Value: val})
			seenNames[headName.String()] = true
		}
	}
	scanner, hasScanner := target.References().(reference.Scanner)
	if !hasScanner {
		scanner, hasScanner = reference.UnwrapAs[reference.Scanner](target.References())
	}
	if !hasScanner {
		return ListReferencesResult{}, &object.CapabilityUnavailableError{
			Capability: "reference.Scanner",
			Subject:    "ListReferences",
		}
	}
	for _, pfx := range prefixes {
		if err := scanner.Each(ctx, pfx, func(ent reference.Ref) error {
			if seenNames[ent.Name] {
				return nil
			}
			seenNames[ent.Name] = true
			rawEntries = append(rawEntries, ent)
			return nil
		}); err != nil {
			return ListReferencesResult{}, err
		}
	}

	var records []ReferenceRecord
	for _, ent := range rawEntries {
		if err := ctx.Err(); err != nil {
			return ListReferencesResult{}, err
		}
		rn, nErr := reference.NewName(ent.Name)
		if nErr != nil {
			continue
		}
		shortName := shortDisplayRefName(ent.Name)

		if !matchRefFilterRules(ent.Name, shortName, opts.Namespace, includeRules, opts.MatchAsPath, opts.IgnoreCase) {
			continue
		}
		if len(excludeRules) > 0 && matchRefFilterRules(ent.Name, shortName, opts.Namespace, excludeRules, opts.MatchAsPath, opts.IgnoreCase) {
			continue
		}

		if len(forkedPatterns) > 0 {
			if !strings.HasPrefix(ent.Name, "refs/heads/") {
				continue
			}
			upRef, _, uErr := lookupUpstreamRefForBranch(ctx, target, shortName)
			if uErr != nil {
				return ListReferencesResult{}, uErr
			}
			if upRef.IsZero() || !matchesAnyUpstreamPattern(upRef, forkedPatterns) {
				continue
			}
		}

		rec := ReferenceRecord{
			Name:         rn,
			ShortName:    shortName,
			Current:      !currentBranch.IsZero() && rn == currentBranch,
			CheckedOutIn: slices.Clone(checkedOutWorktrees[ent.Name]),
		}

		if ent.Value.IsSymbolic() {
			rec.SymbolicTarget = ent.Value.Target()
			res, rErr := reference.Resolve(ctx, target.References(), rn)
			if rErr == nil && !res.Unborn && res.ID.IsSet() {
				rec.TargetID = res.ID
			}
		} else {
			rec.TargetID = ent.Value.TargetID()
		}

		var peeledCommit object.Commit
		if rec.TargetID.IsSet() && (needObjectData || needCommitFilter) {
			rawObj, kErr := target.Objects().Object(ctx, rec.TargetID)
			if kErr != nil {
				if errors.Is(kErr, object.ErrNotFound) {
					if needCommitFilter || len(pointsAtSet) > 0 {
						continue
					}
				} else {
					return ListReferencesResult{}, kErr
				}
			} else {
				boundObj := object.BindReader(rawObj, target.Objects())
				sz, sErr := boundObj.Size(ctx)
				if sErr != nil {
					if errors.Is(sErr, object.ErrNotFound) {
						if needCommitFilter || len(pointsAtSet) > 0 {
							continue
						}
					} else {
						return ListReferencesResult{}, sErr
					}
				} else {
					kind := boundObj.Kind()
					rec.ObjectKind = kind
					rec.ObjectSize = sz
					rec.PeeledID = rec.TargetID
					rec.PeeledKind = kind

					if kind == object.KindTag {
						peeledTagObj, tErr := revision.PeelToKind(ctx, boundObj, object.KindTag)
						if tErr != nil {
							return ListReferencesResult{}, tErr
						}
						tagObj := peeledTagObj.(object.Tag)
						tIdent, hasTagger, tiErr := tagObj.Tagger(ctx)
						if tiErr == nil && hasTagger {
							rec.Tagger = &tIdent
						}
						if tCnt, tmErr := tagObj.Message(ctx); tmErr == nil {
							if tMsg, rErr := readMessageString(ctx, tCnt); rErr == nil {
								rec.Subject, rec.Body = splitSubjectBody(tMsg)
							}
						}
						if peeledObj, pErr := revision.PeelNonTag(ctx, boundObj); pErr == nil {
							rec.PeeledID = peeledObj.ID()
							rec.PeeledKind = peeledObj.Kind()
						}
					}

					if rec.PeeledKind == object.KindCommit {
						cObj, cErr := peelIDToCommit(ctx, target.Objects(), rec.PeeledID)
						if cErr != nil {
							return ListReferencesResult{}, cErr
						}
						peeledCommit = cObj
						aIdent, aErr := cObj.Author(ctx)
						if aErr == nil {
							rec.Author = &aIdent
						}
						cIdent, cmErr := cObj.Committer(ctx)
						if cmErr == nil {
							rec.Committer = &cIdent
						}
						if rec.ObjectKind == object.KindCommit {
							if cCnt, mErr := cObj.Message(ctx); mErr == nil {
								if cMsg, rErr := readMessageString(ctx, cCnt); rErr == nil {
									rec.Subject, rec.Body = splitSubjectBody(cMsg)
								}
							}
						}
					}
				}
			}
		}

		if len(pointsAtSet) > 0 {
			if !pointsAtSet[rec.TargetID] && (!rec.PeeledID.IsSet() || !pointsAtSet[rec.PeeledID]) {
				continue
			}
		}

		if needCommitFilter {
			if peeledCommit == nil {
				continue
			}
			// Contains: at least one `Contains` commit must be an ancestor of `peeledCommit`.
			if len(containsCommits) > 0 {
				matched := false
				for _, cc := range containsCommits {
					anc, aErr := revision.IsAncestor(ctx, cc, peeledCommit)
					if aErr != nil {
						return ListReferencesResult{}, aErr
					}
					if anc.IsAncestor {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			// NoContains: NO `NoContains` commit may be an ancestor of `peeledCommit`.
			if len(noContainsCommits) > 0 {
				excluded := false
				for _, nc := range noContainsCommits {
					anc, aErr := revision.IsAncestor(ctx, nc, peeledCommit)
					if aErr != nil {
						return ListReferencesResult{}, aErr
					}
					if anc.IsAncestor {
						excluded = true
						break
					}
				}
				if excluded {
					continue
				}
			}
			// MergedInto: `peeledCommit` must be an ancestor of at least one `MergedInto` commit.
			if len(mergedCommits) > 0 {
				merged := false
				for _, mc := range mergedCommits {
					anc, aErr := revision.IsAncestor(ctx, peeledCommit, mc)
					if aErr != nil {
						return ListReferencesResult{}, aErr
					}
					if anc.IsAncestor {
						merged = true
						break
					}
				}
				if !merged {
					continue
				}
			}
			// NoMergedInto: `peeledCommit` must NOT be an ancestor of ALL `NoMergedInto` commits
			// (matching `git branch --no-merged A --no-merged B`: excluded if reachable from ANY of them).
			if len(noMergedCommits) > 0 {
				alreadyMerged := false
				for _, nm := range noMergedCommits {
					anc, aErr := revision.IsAncestor(ctx, peeledCommit, nm)
					if aErr != nil {
						return ListReferencesResult{}, aErr
					}
					if anc.IsAncestor {
						alreadyMerged = true
						break
					}
				}
				if alreadyMerged {
					continue
				}
			}
		}

		if (opts.IncludeUpstream || opts.IncludeAheadBehind) && strings.HasPrefix(ent.Name, "refs/heads/") {
			var uMeta UpstreamMetadata
			hasMeta := false
			if target.Config() != nil {
				info, lErr := target.Config().LookupBranchTracking(ctx, shortName, target.Format(), target.References())
				if lErr != nil {
					return ListReferencesResult{}, lErr
				}
				if info.HasTracking || !info.UpstreamRef.IsZero() {
					hasMeta = true
					uMeta.Remote = info.RemoteName
					uMeta.MergeRefs = mergeRefStrings(info.MergeRefs)
					uMeta.Rebase = formatRebaseInfo(info)
					uMeta.Upstream = info.UpstreamRef
				}
			} else if target.Tracking() != nil {
				if bt, ok := target.Tracking().LookupBranchTracking(shortName); ok && !bt.Upstream.IsZero() {
					hasMeta = true
					uMeta.Upstream = bt.Upstream
				}
			}
			if hasMeta {
				if !uMeta.Upstream.IsZero() {
					upCommit, hasUpCommit, uResErr := resolveRefCommitOptional(ctx, target, uMeta.Upstream)
					if uResErr != nil {
						return ListReferencesResult{}, uResErr
					}
					if !hasUpCommit {
						uMeta.Gone = true
					} else if opts.IncludeAheadBehind {
						if peeledCommit == nil && rec.TargetID.IsSet() {
							peeledCommit, _ = peelIDToCommit(ctx, target.Objects(), rec.TargetID)
						}
						if peeledCommit != nil {
							ab, abErr := revision.AheadBehind(ctx, peeledCommit, upCommit)
							if abErr != nil {
								return ListReferencesResult{}, abErr
							}
							uMeta.Ahead = ab.Ahead
							uMeta.Behind = ab.Behind
						}
					}
				} else {
					uMeta.Gone = true
				}
				rec.Upstream = &uMeta
			}
		}

		records = append(records, rec)
	}

	slices.SortStableFunc(records, func(a, b ReferenceRecord) int {
		for _, sk := range sortKeys {
			c := compareReferenceRecordByField(a, b, sk.Field, verSuffixes)
			if c != 0 {
				if sk.Descending {
					return -c
				}
				return c
			}
		}
		return strings.Compare(a.Name.String(), b.Name.String())
	})

	return ListReferencesResult{
		Records: records,
	}, nil
}

func recordTimestamp(rec ReferenceRecord, field settings.SortField) int64 {
	switch field {
	case settings.SortFieldAuthorDate:
		if rec.Author != nil {
			return rec.Author.When.Seconds
		}
		return 0
	case settings.SortFieldCommitterDate:
		if rec.Committer != nil {
			return rec.Committer.When.Seconds
		}
		return 0
	case settings.SortFieldTaggerDate:
		if rec.Tagger != nil {
			return rec.Tagger.When.Seconds
		}
		return 0
	case settings.SortFieldCreatorDate:
		if rec.Tagger != nil {
			return rec.Tagger.When.Seconds
		}
		if rec.Committer != nil {
			return rec.Committer.When.Seconds
		}
		if rec.Author != nil {
			return rec.Author.When.Seconds
		}
		return 0
	default:
		return 0
	}
}

func compareReferenceRecordByField(a, b ReferenceRecord, field settings.SortField, verSuffixes []string) int {
	switch field {
	case settings.SortFieldRefName:
		return strings.Compare(a.Name.String(), b.Name.String())
	case settings.SortFieldVersionRefName:
		return CompareVersion(a.Name.String(), b.Name.String(), verSuffixes)
	case settings.SortFieldObjectSize:
		return cmp.Compare(a.ObjectSize, b.ObjectSize)
	case settings.SortFieldAuthorDate, settings.SortFieldCommitterDate, settings.SortFieldTaggerDate, settings.SortFieldCreatorDate:
		return cmp.Compare(recordTimestamp(a, field), recordTimestamp(b, field))
	default:
		return 0
	}
}
