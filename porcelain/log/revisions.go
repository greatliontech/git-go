package log

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
)

// HiddenRefSection identifies a `hideRefs` configuration section for
// `--exclude-hidden`.
type HiddenRefSection string

const (
	// HiddenSectionFetch selects `transfer.hideRefs` + `fetch.hideRefs`.
	HiddenSectionFetch HiddenRefSection = "fetch"
	// HiddenSectionReceive selects `transfer.hideRefs` + `receive.hideRefs`.
	HiddenSectionReceive HiddenRefSection = "receive"
	// HiddenSectionUploadPack selects `transfer.hideRefs` + `uploadpack.hideRefs`.
	HiddenSectionUploadPack HiddenRefSection = "uploadpack"
)

// Valid reports whether s is `"fetch"`, `"receive"`, or `"uploadpack"`.
func (s HiddenRefSection) Valid() bool {
	switch s {
	case HiddenSectionFetch, HiddenSectionReceive, HiddenSectionUploadPack:
		return true
	default:
		return false
	}
}

// SelectorKind classifies a revision-set enumeration selector or explicit
// revision operand.
type SelectorKind uint8

const (
	selectorInvalid SelectorKind = iota
	// SelectorOperand resolves an explicit revision/range expression or direct
	// object ID/commit/symmetric-pair tip.
	SelectorOperand
	// SelectorAll enumerates `refs/*` and `HEAD` (plus other worktrees' `HEAD`s
	// unless `SingleWorktree` is true).
	SelectorAll
	// SelectorBranches enumerates `refs/heads/` filtered by an optional sub-prefix pattern.
	SelectorBranches
	// SelectorTags enumerates `refs/tags/` filtered by an optional sub-prefix pattern.
	SelectorTags
	// SelectorRemotes enumerates `refs/remotes/` filtered by an optional sub-prefix pattern.
	SelectorRemotes
	// SelectorGlob enumerates `refs/`-prefixed glob matches (appending `/*` when `?`, `*`, and `[` are absent).
	SelectorGlob
	// SelectorReflog enumerates non-zero old/new object IDs across reference histories.
	SelectorReflog
	// SelectorAlternateRefs enumerates tips advertised by `Target.AlternateRefs`.
	SelectorAlternateRefs
)

// Valid reports whether k is a recognized [SelectorKind].
func (k SelectorKind) Valid() bool {
	return k >= SelectorOperand && k <= SelectorAlternateRefs
}

// String returns the canonical name of k.
func (k SelectorKind) String() string {
	switch k {
	case SelectorOperand:
		return "operand"
	case SelectorAll:
		return "all"
	case SelectorBranches:
		return "branches"
	case SelectorTags:
		return "tags"
	case SelectorRemotes:
		return "remotes"
	case SelectorGlob:
		return "glob"
	case SelectorReflog:
		return "reflog"
	case SelectorAlternateRefs:
		return "alternate-refs"
	default:
		return fmt.Sprintf("SelectorKind(%d)", uint8(k))
	}
}

// RevisionSelector specifies one ordered revision-set enumeration step or
// explicit operand.
type RevisionSelector struct {
	Kind            SelectorKind
	Expression      string
	ID              object.ID
	Commit          object.Commit
	Symmetric       *revision.SymmetricPair
	Spelling        string
	LeftSpelling    string
	RightSpelling   string
	Pattern         string
	Matcher         pattern.Matcher
	Negative        bool
	SingleWorktree  bool
	ExcludeGlobs    []string
	ExcludeMatchers []pattern.Matcher
	ExcludeHidden   []HiddenRefSection
}

// OperandSelector constructs a positive or negative explicit expression
// [RevisionSelector].
func OperandSelector(expr string) RevisionSelector {
	return RevisionSelector{Kind: SelectorOperand, Expression: expr}
}

// IDSelector constructs a positive or negative direct-[object.ID]
// [RevisionSelector] with optional source spelling.
func IDSelector(id object.ID, negative bool, spelling string) RevisionSelector {
	return RevisionSelector{
		Kind:     SelectorOperand,
		ID:       id,
		Negative: negative,
		Spelling: spelling,
	}
}

// CommitSelector constructs a positive or negative direct-[object.Commit]
// [RevisionSelector] with optional source spelling.
func CommitSelector(cm object.Commit, negative bool, spelling string) RevisionSelector {
	return RevisionSelector{
		Kind:     SelectorOperand,
		Commit:   cm,
		Negative: negative,
		Spelling: spelling,
	}
}

// SymmetricSelector constructs a direct programmatic symmetric-difference
// (`left...right`) [RevisionSelector] without synthesizing revision text.
func SymmetricSelector(left, right object.Commit, leftSpelling, rightSpelling string) RevisionSelector {
	return RevisionSelector{
		Kind:          SelectorOperand,
		Symmetric:     &revision.SymmetricPair{Left: left, Right: right},
		LeftSpelling:  leftSpelling,
		RightSpelling: rightSpelling,
	}
}

// DecorationMode controls explicit upfront reference decoration loading.
type DecorationMode uint8

const (
	// DecorateNone omits reference decorations (default).
	DecorateNone DecorationMode = iota
	// DecorateShort formats short display names (`main`, `origin/main`, `tag: v1.0`).
	DecorateShort
	// DecorateFull preserves full `refs/...` display names (`refs/heads/main`, `tag: refs/tags/v1.0`).
	DecorateFull
)

// Valid reports whether m is a recognized [DecorationMode].
func (m DecorationMode) Valid() bool {
	return m <= DecorateFull
}

// String returns the canonical name of m.
func (m DecorationMode) String() string {
	switch m {
	case DecorateNone:
		return "none"
	case DecorateShort:
		return "short"
	case DecorateFull:
		return "full"
	default:
		return fmt.Sprintf("DecorationMode(%d)", uint8(m))
	}
}

// DecorationKind classifies a reference decoration attached to a commit.
type DecorationKind uint8

const (
	// DecorationHEAD identifies a HEAD decoration.
	DecorationHEAD DecorationKind = iota + 1
	// DecorationBranch identifies a local branch decoration (refs/heads/*).
	DecorationBranch
	// DecorationRemoteBranch identifies a remote-tracking branch decoration (refs/remotes/*).
	DecorationRemoteBranch
	// DecorationTag identifies a tag decoration (refs/tags/*).
	DecorationTag
	// DecorationStash identifies a stash reference decoration (refs/stash).
	DecorationStash
	// DecorationOther identifies a decoration outside standard branch, tag, and stash hierarchies.
	DecorationOther
)

// Valid reports whether k is a recognized [DecorationKind].
func (k DecorationKind) Valid() bool {
	return k >= DecorationHEAD && k <= DecorationOther
}

// String returns the canonical name of k.
func (k DecorationKind) String() string {
	switch k {
	case DecorationHEAD:
		return "HEAD"
	case DecorationBranch:
		return "branch"
	case DecorationRemoteBranch:
		return "remote-branch"
	case DecorationTag:
		return "tag"
	case DecorationStash:
		return "stash"
	case DecorationOther:
		return "other"
	default:
		return fmt.Sprintf("DecorationKind(%d)", uint8(k))
	}
}

// Decoration associates a reference (or `HEAD`) with a commit ID.
type Decoration struct {
	Kind         DecorationKind
	RefName      reference.Name
	DisplayName  string
	TargetBranch reference.Name
}

type resolvedRevisions struct {
	walk            revision.WalkDefinition
	explicitRoots   []revision.ExplicitRoot
	tipSources      map[object.ID]string
	tipOrder        []object.ID
	hasAnyInput     bool
	hasNegativeOnly bool
}

type revisionEvalInput struct {
	op             string
	operands       []string
	selectors      []RevisionSelector
	defaultHEAD    bool
	ignoreMissing  bool
	trackSources   bool
	includeObjects bool
	singleWorktree bool
	nsPrefix       namespace.Prefix
	commandPrefix  string
	regexLocale    regex.Locale
	hideRules      map[HiddenRefSection][]refpolicy.HideRefRule
	disambiguate   revision.DisambiguationHint
	dateParser     revparse.DateParser
	tracking       revision.TrackingSource
	opNames        revparse.OperationNameSource
	regexCompiler  regex.Compiler
	globCompiler   pattern.GlobCompiler
	events         EventSink
	notices        *[]string
}

func stripNamespacePrefix(fullName string, nsPrefix namespace.Prefix) string {
	if nsPrefix.IsZero() {
		return fullName
	}
	if after, ok := strings.CutPrefix(fullName, nsPrefix.String()); ok {
		return after
	}
	return ""
}

func compileWildmatch(op string, glob pattern.GlobCompiler, pat string, pathname bool) (pattern.Matcher, error) {
	if glob != nil {
		if fn, ok := glob.(pattern.GlobCompilerFunc); ok && fn == nil {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "GlobCompiler",
				Reason:    "typed-nil GlobCompilerFunc",
			}
		}
		m, err := glob.CompileGlob(pat, pattern.GlobOptions{Pathname: pathname, CaseFold: false})
		if err != nil {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "GlobCompiler",
				Value:     pat,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		if m == nil {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "GlobCompiler",
				Value:     pat,
				Reason:    "GlobCompiler returned nil Matcher",
			}
		}
		return m, nil
	}
	return wildmatch.Compile(pat, wildmatch.Options{Pathname: pathname, CaseFold: false}), nil
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "?*[")
}

func compilePrefixSelectorMatcher(op string, glob pattern.GlobCompiler, prefix string, sel RevisionSelector) (func(string) bool, error) {
	if sel.Matcher != nil {
		m := sel.Matcher
		return func(fullRefName string) bool {
			after, ok := strings.CutPrefix(fullRefName, prefix)
			return ok && after != "" && m.Match(after)
		}, nil
	}
	subPattern := sel.Pattern
	if subPattern == "" {
		return func(fullRefName string) bool {
			after, ok := strings.CutPrefix(fullRefName, prefix)
			return ok && after != ""
		}, nil
	}
	if !hasGlobMeta(subPattern) {
		norm := strings.TrimSuffix(subPattern, "/")
		return func(fullRefName string) bool {
			after, ok := strings.CutPrefix(fullRefName, prefix)
			if !ok || after == "" {
				return false
			}
			return after == norm || strings.HasPrefix(after, norm+"/")
		}, nil
	}
	m, err := compileWildmatch(op, glob, subPattern, false)
	if err != nil {
		return nil, err
	}
	return func(fullRefName string) bool {
		after, ok := strings.CutPrefix(fullRefName, prefix)
		return ok && after != "" && m.Match(after)
	}, nil
}

func normalizeGlobSelectorPattern(raw string) string {
	pat := strings.TrimPrefix(raw, "/")
	if !strings.HasPrefix(pat, "refs/") && pat != "refs" {
		pat = "refs/" + pat
	}
	if !hasGlobMeta(pat) {
		pat = strings.TrimSuffix(pat, "/") + "/*"
	}
	return pat
}

func isMissingRevisionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, object.ErrNotFound) || errors.Is(err, reference.ErrNotExist) {
		return true
	}
	var unk *revision.UnknownRevisionError
	return errors.As(err, &unk)
}

func isPromisedErr(err error) bool {
	var p interface{ IsPromised() bool }
	return errors.As(err, &p) && p.IsPromised()
}

func isSkippableEnumeratedRefError(err error, ignoreMissing bool) bool {
	if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrUnresolvable) {
		return true
	}
	return ignoreMissing && isMissingRevisionError(err)
}

func validateSelectorStep(op string, format object.Format, pOpts revparse.ParseOptions, sel RevisionSelector) error {
	if !sel.Kind.Valid() {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Selectors.Kind",
			Value:     sel.Kind.String(),
			Reason:    "unknown revision selector kind",
		}
	}
	if len(sel.ExcludeHidden) > 1 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "ExcludeHidden",
			Reason:    "at most one hidden-ref section may be specified per selector",
		}
	}
	for _, hs := range sel.ExcludeHidden {
		if !hs.Valid() {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "ExcludeHidden",
				Value:     string(hs),
				Reason:    "invalid hidden-ref section (want fetch, receive, or uploadpack)",
			}
		}
	}
	if len(sel.ExcludeHidden) > 0 && sel.Kind != SelectorAll && sel.Kind != SelectorGlob {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "ExcludeHidden",
			Value:     sel.Kind.String(),
			Reason:    "hidden-ref exclusion is only supported with all-references or glob selectors",
		}
	}
	if fn, ok := sel.Matcher.(pattern.Func); ok && fn == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Selectors.Matcher",
			Reason:    "Matcher must not be a nil pattern.Func",
		}
	}
	for _, m := range sel.ExcludeMatchers {
		if m == nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "Selectors.ExcludeMatchers",
				Reason:    "ExcludeMatchers element must not be nil",
			}
		}
		if fn, ok := m.(pattern.Func); ok && fn == nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "Selectors.ExcludeMatchers",
				Reason:    "ExcludeMatchers element must not be a nil pattern.Func",
			}
		}
	}
	if sel.Pattern != "" && sel.Matcher != nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Selectors.Matcher",
			Reason:    "cannot specify both Pattern and Matcher on RevisionSelector",
		}
	}
	if sel.Kind == SelectorGlob && strings.TrimSpace(sel.Pattern) == "" && sel.Matcher == nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Selectors.Pattern",
			Reason:    "glob selector requires a non-empty Pattern or non-nil Matcher",
		}
	}
	if sel.Kind != SelectorBranches && sel.Kind != SelectorTags && sel.Kind != SelectorRemotes && sel.Kind != SelectorGlob {
		if sel.Pattern != "" {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "Selectors.Pattern",
				Value:     sel.Pattern,
				Reason:    fmt.Sprintf("%s selector does not accept a pattern", sel.Kind),
			}
		}
		if sel.Matcher != nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "Selectors.Matcher",
				Value:     sel.Kind.String(),
				Reason:    fmt.Sprintf("%s selector does not accept a Matcher", sel.Kind),
			}
		}
	}
	if sel.Kind == SelectorOperand {
		setCount := 0
		if sel.Expression != "" {
			setCount++
		}
		if sel.ID.IsSet() {
			setCount++
		}
		if sel.Commit != nil {
			setCount++
		}
		if sel.Symmetric != nil {
			setCount++
		}
		if setCount != 1 {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "Selectors",
				Reason:    "operand selector requires exactly one of Expression, ID, Commit, or Symmetric",
			}
		}
		if sel.Expression != "" {
			parsed, pErr := revparse.ParseWithOptions(format, sel.Expression, pOpts)
			if pErr != nil {
				return pErr
			}
			if sel.Negative && parsed.IsRange() {
				return &InvalidOptionsError{
					Operation: op,
					Option:    "Selectors.Negative",
					Value:     sel.Expression,
					Reason:    "cannot negate a range revision expression",
				}
			}
		}
		if sel.ID.IsSet() {
			if format.Valid() && sel.ID.Format() != format {
				return &object.FormatMismatchError{Expected: format, Actual: sel.ID.Format()}
			}
			if sel.ID.IsNull() {
				return &InvalidOptionsError{
					Operation: op,
					Option:    "Selectors.ID",
					Reason:    "operand object ID must not be null",
				}
			}
		}
		if sel.Commit != nil {
			if format.Valid() && sel.Commit.Format() != format {
				return &object.FormatMismatchError{Expected: format, Actual: sel.Commit.Format()}
			}
		}
		if sel.Symmetric != nil {
			if sel.Negative {
				return &InvalidOptionsError{
					Operation: op,
					Option:    "Selectors.Negative",
					Reason:    "cannot negate a symmetric revision selector",
				}
			}
			if sel.Symmetric.Left == nil || sel.Symmetric.Right == nil {
				return &InvalidOptionsError{
					Operation: op,
					Option:    "Selectors.Symmetric",
					Reason:    "symmetric selector requires non-nil Left and Right commits",
				}
			}
			if format.Valid() && sel.Symmetric.Left.Format() != format {
				return &object.FormatMismatchError{Expected: format, Actual: sel.Symmetric.Left.Format()}
			}
			if format.Valid() && sel.Symmetric.Right.Format() != format {
				return &object.FormatMismatchError{Expected: format, Actual: sel.Symmetric.Right.Format()}
			}
		}
	}
	return nil
}

func validateAllSelectorSteps(op string, format object.Format, dateParser revparse.DateParser, operands []string, selectors []RevisionSelector) error {
	if len(operands) > 0 && len(selectors) > 0 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "Selectors",
			Reason:    "cannot specify both Operands and Selectors; wrap mixed CLI operands with OperandSelector",
		}
	}
	pOpts := revparse.DefaultParseOptions()
	pOpts.DateParser = dateParser
	for _, opStr := range operands {
		if _, pErr := revparse.ParseWithOptions(format, opStr, pOpts); pErr != nil {
			return pErr
		}
		if err := validateSelectorStep(op, format, pOpts, OperandSelector(opStr)); err != nil {
			return err
		}
	}
	for _, sel := range selectors {
		if err := validateSelectorStep(op, format, pOpts, sel); err != nil {
			return err
		}
	}
	return nil
}

func isPerWorktreeRefName(name reference.Name, headRef reference.Name) bool {
	if name == headRef {
		return true
	}
	s := name.String()
	return s == "HEAD" ||
		strings.HasPrefix(s, "refs/bisect/") ||
		strings.HasPrefix(s, "refs/rewritten/") ||
		strings.HasPrefix(s, "refs/worktree/")
}

func resolveRevisionInputs(ctx context.Context, target Target, in revisionEvalInput) (resolvedRevisions, error) {
	if len(in.operands) > 0 && len(in.selectors) > 0 {
		return resolvedRevisions{}, &InvalidOptionsError{
			Operation: in.op,
			Option:    "Selectors",
			Reason:    "cannot specify both Operands and Selectors; wrap mixed CLI operands with OperandSelector",
		}
	}
	var steps []RevisionSelector
	for _, opStr := range in.operands {
		steps = append(steps, OperandSelector(opStr))
	}
	steps = append(steps, in.selectors...)

	pOpts := revparse.DefaultParseOptions()
	pOpts.DateParser = in.dateParser
	for _, st := range steps {
		if err := validateSelectorStep(in.op, target.format, pOpts, st); err != nil {
			return resolvedRevisions{}, err
		}
	}

	out := resolvedRevisions{
		tipSources: make(map[object.ID]string),
	}

	recordSource := func(id object.ID, spelling string) {
		if !in.trackSources || !id.IsSet() || spelling == "" {
			return
		}
		if _, exists := out.tipSources[id]; !exists {
			out.tipSources[id] = spelling
			out.tipOrder = append(out.tipOrder, id)
		}
	}

	addLoadedObjectTip := func(obj object.Object, negative bool, spelling string) error {
		peeled, pErr := revision.PeelNonTag(ctx, obj)
		if pErr != nil {
			if in.ignoreMissing && isMissingRevisionError(pErr) {
				return nil
			}
			return pErr
		}
		if obj.Kind() == object.KindTag && in.includeObjects {
			root := revision.ExplicitObjectRoot(obj)
			if negative {
				root = revision.ExplicitIDRoot(obj.ID()).WithExcluded(true)
			}
			out.explicitRoots = append(out.explicitRoots, root)
		}
		switch peeled.Kind() {
		case object.KindCommit:
			cm := peeled.(object.Commit)
			if negative {
				out.walk.Excludes = append(out.walk.Excludes, cm)
			} else {
				out.walk.Starts = append(out.walk.Starts, cm)
				recordSource(cm.ID(), cmp.Or(spelling, obj.ID().String()))
			}
		case object.KindTree, object.KindBlob:
			if in.includeObjects {
				if negative {
					out.explicitRoots = append(out.explicitRoots, revision.ExplicitIDRoot(peeled.ID()).WithExcluded(true))
				} else {
					out.explicitRoots = append(out.explicitRoots, revision.ExplicitObjectRoot(peeled))
				}
			}
		}
		return nil
	}

	addObjectTip := func(id object.ID, negative bool, spelling string) error {
		out.hasAnyInput = true
		obj, oErr := target.objs.Object(ctx, id)
		if oErr != nil {
			if in.ignoreMissing && isMissingRevisionError(oErr) {
				return nil
			}
			return oErr
		}
		return addLoadedObjectTip(obj, negative, cmp.Or(spelling, id.String()))
	}

	buildResolveOpts := func() revparse.ResolveOptions {
		ro := revparse.DefaultResolveOptions()
		ro.Disambiguate = in.disambiguate
		ro.DateParser = in.dateParser
		ro.Tracking = in.tracking
		ro.OperationNames = in.opNames
		ro.RegexCompiler = in.regexCompiler
		ro.RegexLocale = in.regexLocale
		ro.CommandPrefix = in.commandPrefix
		ro.History = target.historySource()
		if target.idx != nil {
			ro.Index = target.idx
		}
		return ro
	}

	compiledExcludes := make([][]pattern.Matcher, len(steps))
	for i, sel := range steps {
		if len(sel.ExcludeGlobs) == 0 {
			continue
		}
		ms := make([]pattern.Matcher, len(sel.ExcludeGlobs))
		for j, pat := range sel.ExcludeGlobs {
			m, err := compileWildmatch(in.op, in.globCompiler, pat, false)
			if err != nil {
				return resolvedRevisions{}, err
			}
			ms[j] = m
		}
		compiledExcludes[i] = ms
	}

	var curExcludes []pattern.Matcher
	isExcludedRef := func(refName string, sel RevisionSelector) bool {
		for _, m := range curExcludes {
			if m.Match(refName) {
				return true
			}
		}
		for _, m := range sel.ExcludeMatchers {
			if m.Match(refName) {
				return true
			}
		}
		for _, sec := range sel.ExcludeHidden {
			if rules := in.hideRules[sec]; len(rules) > 0 {
				stripped := stripNamespacePrefix(refName, in.nsPrefix)
				if refpolicy.IsReferenceHidden(stripped, refName, rules) {
					return true
				}
			}
		}
		return false
	}

	scanRefs := func(sel RevisionSelector, accept func(name string) bool) error {
		if target.refs == nil {
			return &object.CapabilityUnavailableError{
				Capability: "reference.Scanner",
				Subject:    in.op,
			}
		}
		sc, ok := reference.UnwrapAs[reference.Scanner](target.refs)
		if !ok {
			return &object.CapabilityUnavailableError{
				Capability: "reference.Scanner",
				Subject:    in.op,
			}
		}
		return sc.Each(ctx, "", func(r reference.Ref) error {
			if r.Broken {
				return nil
			}
			name := r.ValidName
			val := r.Value
			ns := name.String()
			if !accept(ns) || isExcludedRef(ns, sel) {
				return nil
			}
			var targetID object.ID
			if val.IsDirect() {
				targetID = val.TargetID()
			} else {
				res, rErr := reference.Resolve(ctx, target.refs, name)
				if rErr != nil {
					if isSkippableEnumeratedRefError(rErr, in.ignoreMissing) {
						return nil
					}
					return rErr
				}
				if res.Unborn || res.ID.IsAbsent() {
					return nil
				}
				targetID = res.ID
			}
			return addObjectTip(targetID, sel.Negative, ns)
		})
	}

	for stepIdx, sel := range steps {
		curExcludes = compiledExcludes[stepIdx]
		if cErr := ctx.Err(); cErr != nil {
			return resolvedRevisions{}, cErr
		}
		switch sel.Kind {
		case SelectorOperand:
			if sel.Symmetric != nil {
				out.hasAnyInput = true
				if out.walk.Symmetric != nil {
					return resolvedRevisions{}, &InvalidOptionsError{
						Operation: in.op,
						Option:    "Selectors.Symmetric",
						Reason:    "multiple symmetric A...B ranges are not supported in a single walk",
					}
				}
				cp := *sel.Symmetric
				out.walk.Symmetric = &cp
				recordSource(cp.Left.ID(), cmp.Or(sel.LeftSpelling, cp.Left.ID().String()))
				recordSource(cp.Right.ID(), cmp.Or(sel.RightSpelling, cp.Right.ID().String()))
				continue
			}
			if sel.Commit != nil {
				out.hasAnyInput = true
				if sel.Negative {
					out.walk.Excludes = append(out.walk.Excludes, sel.Commit)
				} else {
					out.walk.Starts = append(out.walk.Starts, sel.Commit)
					recordSource(sel.Commit.ID(), cmp.Or(sel.Spelling, sel.Commit.ID().String()))
				}
				continue
			}
			if sel.ID.IsSet() {
				if err := addObjectTip(sel.ID, sel.Negative, cmp.Or(sel.Spelling, sel.ID.String())); err != nil {
					return resolvedRevisions{}, err
				}
				continue
			}
			out.hasAnyInput = true
			exprStr := sel.Expression
			ro := buildResolveOpts()
			parsed, pErr := revparse.ParseWithOptions(target.format, exprStr, pOpts)
			if pErr != nil {
				return resolvedRevisions{}, pErr
			}
			if sel.Negative && parsed.IsRange() {
				return resolvedRevisions{}, &InvalidOptionsError{
					Operation: in.op,
					Option:    "Selectors.Negative",
					Value:     sel.Expression,
					Reason:    "cannot negate a range revision expression",
				}
			}
			if inner, isNeg := parsed.NegativeTarget(); isNeg {
				objRes, eErr := revparse.ResolveObject(ctx, target.objs, target.aliasedRefs(), inner, ro)
				if eErr != nil {
					if in.ignoreMissing && isMissingRevisionError(eErr) {
						continue
					}
					return resolvedRevisions{}, eErr
				}
				if err := addObjectTip(objRes.ID, true, cmp.Or(sel.Spelling, exprStr)); err != nil {
					return resolvedRevisions{}, err
				}
				continue
			}
			res, eErr := revparse.Eval(ctx, target.objs, target.aliasedRefs(), parsed, ro)
			if eErr != nil {
				if in.ignoreMissing && isMissingRevisionError(eErr) {
					continue
				}
				return resolvedRevisions{}, eErr
			}
			if !res.IsRange {
				sp := cmp.Or(sel.Spelling, sel.Expression)
				if err := addObjectTip(res.Object.ID, sel.Negative, sp); err != nil {
					return resolvedRevisions{}, err
				}
			} else {
				rr := res.Range
				if rr.Walk.Symmetric != nil {
					if out.walk.Symmetric != nil {
						return resolvedRevisions{}, &InvalidOptionsError{
							Operation: in.op,
							Option:    "Operands",
							Value:     sel.Expression,
							Reason:    "multiple symmetric A...B ranges are not supported in a single walk",
						}
					}
					cp := *rr.Walk.Symmetric
					out.walk.Symmetric = &cp
					leftExpr, rightExpr, _ := parsed.RangeEndpoints()
					leftSp, _ := leftExpr.Spelling()
					rightSp, _ := rightExpr.Spelling()
					recordSource(cp.Left.ID(), cmp.Or(sel.LeftSpelling, leftSp, exprStr))
					recordSource(cp.Right.ID(), cmp.Or(sel.RightSpelling, rightSp, exprStr))
				}
				for _, st := range rr.Walk.Starts {
					out.walk.Starts = append(out.walk.Starts, st)
					sp := exprStr
					if rr.Kind == revparse.RangeTwoDot {
						if _, rhsExpr, ok := parsed.RangeEndpoints(); ok {
							if rhs, hasSp := rhsExpr.Spelling(); hasSp && rhs != "" {
								sp = rhs
							}
						}
					}
					recordSource(st.ID(), cmp.Or(sel.Spelling, sp))
				}
				out.walk.Excludes = append(out.walk.Excludes, rr.Walk.Excludes...)
			}

		case SelectorAll:
			out.hasAnyInput = true
			if err := scanRefs(sel, func(ns string) bool {
				return strings.HasPrefix(ns, "refs/")
			}); err != nil {
				return resolvedRevisions{}, err
			}
			headRef := target.HeadRef()
			headStr := headRef.String()
			if target.refs != nil && !isExcludedRef(headStr, sel) {
				hRes, hErr := reference.Resolve(ctx, target.refs, headRef)
				if hErr != nil {
					if !isSkippableEnumeratedRefError(hErr, in.ignoreMissing) {
						return resolvedRevisions{}, hErr
					}
				} else if !hRes.Unborn && !hRes.ID.IsAbsent() {
					if err := addObjectTip(hRes.ID, sel.Negative, headStr); err != nil {
						return resolvedRevisions{}, err
					}
				}
			}
			singleWT := sel.SingleWorktree || in.singleWorktree
			if !singleWT && hasWorktreeRefSource(target.worktrees) {
				views, wErr := target.worktrees.WorktreeRefViews(ctx)
				if wErr != nil {
					return resolvedRevisions{}, wErr
				}
				for _, wv := range views {
					hName := wv.HeadRef
					if hName.IsZero() {
						hName = reference.MustNewName("HEAD")
					}
					if wv.References == nil || (sameInterface(wv.References, target.refs) && hName == headRef) {
						continue
					}
					if f, ok := reference.UnwrapAs[object.Formatter](wv.References); ok && f.Format().Valid() && f.Format() != target.format {
						return resolvedRevisions{}, &object.FormatMismatchError{Expected: target.format, Actual: f.Format()}
					}
					lbl := "HEAD"
					if wv.WorktreeID != "" {
						lbl = "worktrees/" + wv.WorktreeID + "/HEAD"
					}
					if isExcludedRef(lbl, sel) {
						continue
					}
					hRes, hErr := reference.Resolve(ctx, wv.References, hName)
					if hErr != nil {
						if isSkippableEnumeratedRefError(hErr, in.ignoreMissing) {
							continue
						}
						return resolvedRevisions{}, hErr
					}
					if hRes.Unborn || hRes.ID.IsAbsent() {
						continue
					}
					if err := addObjectTip(hRes.ID, sel.Negative, lbl); err != nil {
						return resolvedRevisions{}, err
					}
				}
			}

		case SelectorBranches:
			out.hasAnyInput = true
			accept, err := compilePrefixSelectorMatcher(in.op, in.globCompiler, "refs/heads/", sel)
			if err != nil {
				return resolvedRevisions{}, err
			}
			if err := scanRefs(sel, accept); err != nil {
				return resolvedRevisions{}, err
			}

		case SelectorTags:
			out.hasAnyInput = true
			accept, err := compilePrefixSelectorMatcher(in.op, in.globCompiler, "refs/tags/", sel)
			if err != nil {
				return resolvedRevisions{}, err
			}
			if err := scanRefs(sel, accept); err != nil {
				return resolvedRevisions{}, err
			}

		case SelectorRemotes:
			out.hasAnyInput = true
			accept, err := compilePrefixSelectorMatcher(in.op, in.globCompiler, "refs/remotes/", sel)
			if err != nil {
				return resolvedRevisions{}, err
			}
			if err := scanRefs(sel, accept); err != nil {
				return resolvedRevisions{}, err
			}

		case SelectorGlob:
			out.hasAnyInput = true
			matcher := sel.Matcher
			if matcher == nil {
				normPat := normalizeGlobSelectorPattern(sel.Pattern)
				var err error
				matcher, err = compileWildmatch(in.op, in.globCompiler, normPat, false)
				if err != nil {
					return resolvedRevisions{}, err
				}
			}
			if err := scanRefs(sel, func(ns string) bool {
				return matcher.Match(ns)
			}); err != nil {
				return resolvedRevisions{}, err
			}

		case SelectorReflog:
			out.hasAnyInput = true
			if target.reflogs == nil {
				return resolvedRevisions{}, &object.CapabilityUnavailableError{
					Capability: "reflog.Reader",
					Subject:    in.op,
				}
			}
			processReflog := func(rl reflog.Reader, rn reference.Name, display string) error {
				entries, hErr := rl.History(ctx, rn)
				if hErr != nil {
					if errors.Is(hErr, reference.ErrNotExist) {
						return nil
					}
					return hErr
				}
				for _, ent := range entries {
					for _, id := range [2]object.ID{ent.NewID, ent.OldID} {
						if !id.IsSet() || id.IsNull() {
							continue
						}
						obj, oErr := target.objs.Object(ctx, id)
						if oErr != nil {
							if isMissingRevisionError(oErr) {
								emitNotice(ctx, in.events, in.notices, in.op, "reflog", fmt.Sprintf("reflog of %s references pruned object %s", display, id))
								continue
							}
							return oErr
						}
						if err := addLoadedObjectTip(obj, sel.Negative, display); err != nil {
							if isMissingRevisionError(err) {
								emitNotice(ctx, in.events, in.notices, in.op, "reflog", fmt.Sprintf("reflog of %s references pruned target from %s", display, id))
								continue
							}
							return err
						}
					}
				}
				return nil
			}

			var reflogNames []reference.Name
			if ls, ok := reference.UnwrapAs[reflog.Lister](target.reflogs); ok {
				names, lErr := ls.HistoryNames(ctx)
				if lErr != nil {
					return resolvedRevisions{}, lErr
				}
				for _, name := range names {
					if !isExcludedRef(name.String(), sel) {
						reflogNames = append(reflogNames, name)
					}
				}
			} else if target.refs != nil {
				headRef := target.HeadRef()
				if !isExcludedRef(headRef.String(), sel) {
					reflogNames = append(reflogNames, headRef)
				}
				if rsc, ok := reference.UnwrapAs[reference.Scanner](target.refs); ok {
					if sErr := rsc.Each(ctx, "", func(r reference.Ref) error {
						if r.Broken || r.ValidName == headRef {
							return nil
						}
						if !isExcludedRef(r.ValidName.String(), sel) {
							reflogNames = append(reflogNames, r.ValidName)
						}
						return nil
					}); sErr != nil {
						return resolvedRevisions{}, sErr
					}
				}
			}
			for _, rn := range reflogNames {
				if err := processReflog(target.reflogs, rn, rn.String()); err != nil {
					return resolvedRevisions{}, err
				}
			}

			singleWT := sel.SingleWorktree || in.singleWorktree
			if !singleWT && hasWorktreeRefSource(target.worktrees) {
				views, wErr := target.worktrees.WorktreeRefViews(ctx)
				if wErr != nil {
					return resolvedRevisions{}, wErr
				}
				for _, wv := range views {
					rl := wv.Reflogs
					if rl == nil && wv.References != nil {
						if r, ok := reference.UnwrapAs[reflog.Reader](wv.References); ok {
							rl = r
						}
					}
					hName := wv.HeadRef
					if hName.IsZero() {
						hName = reference.MustNewName("HEAD")
					}
					if rl == nil || (sameInterface(rl, target.reflogs) && sameInterface(wv.References, target.refs) && hName == target.HeadRef()) {
						continue
					}
					var wtNames []reference.Name
					if ls, ok := reference.UnwrapAs[reflog.Lister](rl); ok {
						names, lErr := ls.HistoryNames(ctx)
						if lErr != nil {
							return resolvedRevisions{}, lErr
						}
						for _, name := range names {
							if wv.References == nil || isPerWorktreeRefName(name, hName) {
								wtNames = append(wtNames, name)
							}
						}
					} else {
						wtNames = []reference.Name{hName}
					}
					for _, rn := range wtNames {
						disp := rn.String()
						if wv.WorktreeID != "" && isPerWorktreeRefName(rn, hName) {
							disp = "worktrees/" + wv.WorktreeID + "/" + rn.String()
						}
						if isExcludedRef(disp, sel) {
							continue
						}
						if err := processReflog(rl, rn, disp); err != nil {
							return resolvedRevisions{}, err
						}
					}
				}
			}

		case SelectorAlternateRefs:
			out.hasAnyInput = true
			if !hasAlternateRefSource(target.altRefs) {
				continue
			}
			altIDs, aErr := target.altRefs.AlternateRefs(ctx)
			if aErr != nil {
				return resolvedRevisions{}, aErr
			}
			for _, id := range altIDs {
				if !id.IsSet() || id.IsNull() {
					continue
				}
				if err := addObjectTip(id, sel.Negative, id.String()); err != nil {
					return resolvedRevisions{}, err
				}
			}
		}
	}

	if !out.hasAnyInput && in.defaultHEAD {
		headRef := target.HeadRef()
		headStr := headRef.String()
		if target.refs == nil {
			return resolvedRevisions{}, &InvalidOptionsError{
				Operation: in.op,
				Option:    "Operands",
				Reason:    fmt.Sprintf("default %s resolution requires a non-nil reference.Reader on Target", headStr),
			}
		}
		hRes, hErr := reference.Resolve(ctx, target.refs, headRef)
		if hErr != nil {
			if in.ignoreMissing && isMissingRevisionError(hErr) {
				return out, nil
			}
			return resolvedRevisions{}, hErr
		}
		if hRes.Unborn || hRes.ID.IsAbsent() {
			return resolvedRevisions{}, &PreconditionFailedError{
				Operation: in.op,
				Check:     "unborn-head",
				Subject:   headStr,
				Reason:    "current branch does not have any commits yet",
			}
		}
		if err := addObjectTip(hRes.ID, false, headStr); err != nil {
			return resolvedRevisions{}, err
		}
	}

	if len(out.walk.Starts) == 0 && out.walk.Symmetric == nil && len(out.explicitRoots) == 0 && len(out.walk.Excludes) > 0 {
		out.hasNegativeOnly = true
	}

	return out, nil
}

func loadCommitDecorations(ctx context.Context, target Target, mode DecorationMode) (map[object.ID][]Decoration, error) {
	if mode == DecorateNone || target.refs == nil {
		return nil, nil
	}
	sc, ok := reference.UnwrapAs[reference.Scanner](target.refs)
	if !ok {
		return nil, &object.CapabilityUnavailableError{
			Capability: "reference.Scanner",
			Subject:    "Decorations",
		}
	}

	out := make(map[object.ID][]Decoration)
	headRef := target.HeadRef()
	headStr := headRef.String()
	var headBranch reference.Name
	var headCommit object.ID
	if hVal, lErr := target.refs.Lookup(ctx, headRef); lErr == nil {
		if hVal.IsSymbolic() {
			headBranch = hVal.Target()
		}
		hRes, rErr := reference.Resolve(ctx, target.refs, headRef)
		if rErr != nil {
			if !isSkippableEnumeratedRefError(rErr, true) {
				return nil, rErr
			}
		} else if !hRes.Unborn && !hRes.ID.IsAbsent() {
			obj, oErr := target.objs.Object(ctx, hRes.ID)
			if oErr != nil {
				if !errors.Is(oErr, object.ErrNotFound) && !isPromisedErr(oErr) {
					return nil, oErr
				}
			} else {
				peeled, pErr := revision.PeelToCommit(ctx, obj)
				if pErr != nil {
					if !errors.Is(pErr, object.ErrUnexpectedObjectType) && !errors.Is(pErr, object.ErrNotFound) && !isPromisedErr(pErr) {
						return nil, pErr
					}
				} else {
					headCommit = peeled.ID()
				}
			}
		}
	} else if !errors.Is(lErr, reference.ErrNotExist) {
		return nil, lErr
	}

	type rawRef struct {
		name reference.Name
		val  reference.Value
	}
	var allRefs []rawRef
	if err := sc.Each(ctx, "", func(r reference.Ref) error {
		if r.Broken {
			return nil
		}
		allRefs = append(allRefs, rawRef{name: r.ValidName, val: r.Value})
		return nil
	}); err != nil {
		return nil, err
	}
	slices.SortFunc(allRefs, func(a, b rawRef) int {
		return strings.Compare(a.name.String(), b.name.String())
	})

	if !headCommit.IsAbsent() {
		disp := headStr
		if !headBranch.IsZero() {
			brDisp := headBranch.String()
			if mode == DecorateShort {
				brDisp = strings.TrimPrefix(brDisp, "refs/heads/")
			}
			disp = headStr + " -> " + brDisp
		}
		out[headCommit] = append(out[headCommit], Decoration{
			Kind:         DecorationHEAD,
			RefName:      headRef,
			DisplayName:  disp,
			TargetBranch: headBranch,
		})
	}

	for _, rr := range allRefs {
		ns := rr.name.String()
		if rr.name == headRef || ns == "HEAD" {
			continue
		}
		var rawID object.ID
		if rr.val.IsDirect() {
			rawID = rr.val.TargetID()
		} else {
			res, rErr := reference.Resolve(ctx, target.refs, rr.name)
			if rErr != nil {
				if isSkippableEnumeratedRefError(rErr, true) {
					continue
				}
				return nil, rErr
			}
			if res.Unborn || res.ID.IsAbsent() {
				continue
			}
			rawID = res.ID
		}
		obj, oErr := target.objs.Object(ctx, rawID)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) || isPromisedErr(oErr) {
				continue
			}
			return nil, oErr
		}
		peeled, pErr := revision.PeelToCommit(ctx, obj)
		if pErr != nil {
			if errors.Is(pErr, object.ErrUnexpectedObjectType) || errors.Is(pErr, object.ErrNotFound) || isPromisedErr(pErr) {
				continue
			}
			return nil, pErr
		}
		var kind DecorationKind
		disp := ns
		switch {
		case strings.HasPrefix(ns, "refs/heads/"):
			kind = DecorationBranch
			if mode == DecorateShort {
				disp = strings.TrimPrefix(ns, "refs/heads/")
			}
		case strings.HasPrefix(ns, "refs/remotes/"):
			kind = DecorationRemoteBranch
			if mode == DecorateShort {
				disp = strings.TrimPrefix(ns, "refs/remotes/")
			}
		case strings.HasPrefix(ns, "refs/tags/"):
			kind = DecorationTag
			if mode == DecorateShort {
				disp = "tag: " + strings.TrimPrefix(ns, "refs/tags/")
			} else {
				disp = "tag: " + ns
			}
		case ns == "refs/stash":
			kind = DecorationStash
		default:
			kind = DecorationOther
		}
		out[peeled.ID()] = append(out[peeled.ID()], Decoration{
			Kind:        kind,
			RefName:     rr.name,
			DisplayName: disp,
		})
	}
	return out, nil
}
