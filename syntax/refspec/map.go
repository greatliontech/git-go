package refspec

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// ListedRef describes one advertised remote or local reference entry supplied
// to pure mapping. A non-zero `PeeledID` (`PeeledID.IsSet`) denotes a peeled
// annotated tag target.
type ListedRef struct {
	Name          string
	ID            object.ID
	PeeledID      object.ID
	SymrefTarget  string
	IsPeeledEntry bool
}

// FetchCandidate describes one mapped fetch source-to-destination candidate.
// `!Destination.IsZero` reports whether this candidate updates a local
// reference (as opposed to a `FETCH_HEAD`-only candidate).
type FetchCandidate struct {
	SourceName      string
	SourceID        object.ID
	ExactObjectID   bool
	Destination     reference.Name
	Force           bool
	ExplicitOperand bool
	Provenance      []string
}

// PushCandidate describes one mapped push source-to-destination candidate.
type PushCandidate struct {
	SourceName  string
	SourceExpr  string
	SourceID    object.ID
	Delete      bool
	Destination reference.Name
	Force       bool
	Provenance  []string
}

// FetchMapRequest supplies the pure inputs to [MapFetch].
type FetchMapRequest struct {
	Format           object.Format
	Specs            []Spec
	ExplicitOperands bool
	RemoteRefs       []ListedRef
	LocalRefs        []ListedRef
	Validator        reference.Validator
}

// PushMapRequest supplies the pure inputs to [MapPush].
type PushMapRequest struct {
	Format              object.Format
	Specs               []Spec
	LocalRefs           []ListedRef
	RemoteRefs          []ListedRef
	ResolvedExpressions map[string]object.ID
	Validator           reference.Validator
}

// IsExcludedByNegative reports whether `refName` matches any negative refspec
// in `specs`.
func IsExcludedByNegative(specs []Spec, refName string) bool {
	for _, s := range specs {
		if s.MatchesNegative(refName) {
			return true
		}
	}
	return false
}

// QueryDestination evaluates `srcName` forward across `specs` (honoring negative
// `^` refspec exclusions and explicit empty-destination `refs/heads/x:` specs),
// returning the first matching destination and `matched == true` (`dst == ""`
// with `matched == true` indicates an explicit empty destination).
func QueryDestination(specs []Spec, srcName string) (dst string, matched bool) {
	if IsExcludedByNegative(specs, srcName) {
		return "", false
	}
	for _, s := range specs {
		if s.Negative() || s.Matching() {
			continue
		}
		switch s.DestinationKind() {
		case DestOmitted:
			continue
		case DestEmpty:
			if s.Source() == srcName {
				return "", true
			}
		case DestName, DestPattern:
			if mapped, ok := s.MapSourceToDestination(srcName); ok {
				return mapped, true
			}
		}
	}
	return "", false
}

// QuerySource evaluates `dstName` in reverse across `specs` (honoring negative
// `^` refspec exclusions on the mapped source), returning the first matching
// source reference name and `matched == true`.
func QuerySource(specs []Spec, dstName string) (src string, matched bool) {
	var firstSrc string
	found := false
	for _, s := range specs {
		if mapped, ok := s.MapDestinationToSource(dstName); ok {
			if IsExcludedByNegative(specs, mapped) {
				return "", false
			}
			if !found {
				firstSrc = mapped
				found = true
			}
		}
	}
	if !found {
		return "", false
	}
	return firstSrc, true
}

// QualifyFetchDestinationString qualifies a non-empty fetch `<dst>` string
// (including wildcard patterns such as `remotes/origin/*`) under Git's fetch
// destination qualification rules.
func QualifyFetchDestinationString(dst string) string {
	switch {
	case dst == "" || strings.HasPrefix(dst, "refs/"):
		return dst
	case strings.HasPrefix(dst, "heads/"), strings.HasPrefix(dst, "tags/"), strings.HasPrefix(dst, "remotes/"):
		return "refs/" + dst
	default:
		return "refs/heads/" + dst
	}
}

// QualifyFetchDestination qualifies a non-empty fetch `<dst>` under Git's
// rules:
//   - starts with `refs/` -> `<dst>`
//   - starts with `heads/`, `tags/`, or `remotes/` -> `refs/<dst>`
//   - otherwise -> `refs/heads/<dst>`
//
// When `validator` is nil, only wire-level [reference.NewName] framing is
// enforced; callers requiring Git `check-ref-format` admission supply their
// store's [reference.Validator] (such as `policy/refpolicy`).
func QualifyFetchDestination(ctx context.Context, dst string, validator reference.Validator) (reference.Name, error) {
	if ctx == nil {
		panic("refspec: nil context.Context in QualifyFetchDestination is misuse")
	}
	if dst == "" {
		return reference.Name{}, &reference.InvalidNameError{
			Name:   dst,
			Reason: "fetch destination must not be empty",
		}
	}
	return ValidateMappedRefName(ctx, QualifyFetchDestinationString(dst), validator)
}

// ValidateMappedRefName validates raw against wire-level [reference.NewName]
// framing and optional `validator` (`ValidateOpUpdateOperand`, `SkipObjectCheck: true`).
func ValidateMappedRefName(ctx context.Context, raw string, validator reference.Validator) (reference.Name, error) {
	if ctx == nil {
		panic("refspec: nil context.Context in ValidateMappedRefName is misuse")
	}
	n, err := reference.NewName(raw)
	if err != nil {
		return reference.Name{}, err
	}
	v := reference.NormalizeValidator(validator)
	if v != nil {
		if vErr := v.Validate(ctx, reference.ValidationRequest{
			Op:              reference.ValidateOpUpdateOperand,
			OriginalName:    n,
			TargetName:      n,
			SkipObjectCheck: true,
		}); vErr != nil {
			return reference.Name{}, vErr
		}
	}
	if err := ctx.Err(); err != nil {
		return reference.Name{}, err
	}
	return n, nil
}

func validateMappedRefName(ctx context.Context, raw string, validator reference.Validator) (reference.Name, error) {
	return ValidateMappedRefName(ctx, raw, validator)
}

func validateListedRefFormats(mode Mode, explicitFmt object.Format, specs []Spec, lists ...[]ListedRef) (object.Format, error) {
	active := explicitFmt
	if active != 0 && !active.Valid() {
		return 0, &InvalidRefspecError{
			Mode:   mode,
			Field:  "Format",
			Reason: "Format must be zero, SHA1, or SHA256",
		}
	}
	checkID := func(field string, id object.ID) error {
		if !id.IsSet() {
			return nil
		}
		if active == 0 {
			active = id.Format()
			return nil
		}
		if id.Format() != active {
			return &InvalidRefspecError{
				Mode:   mode,
				Field:  field,
				Reason: fmt.Sprintf("object ID format %s does not match expected %s", id.Format(), active),
			}
		}
		return nil
	}
	for _, s := range specs {
		if id, ok := s.ExactObjectID(); ok {
			if err := checkID("Specs", id); err != nil {
				return 0, err
			}
		}
	}
	for _, l := range lists {
		for _, r := range l {
			if err := checkID("ListedRef.ID", r.ID); err != nil {
				return 0, err
			}
			if err := checkID("ListedRef.PeeledID", r.PeeledID); err != nil {
				return 0, err
			}
		}
	}
	return active, nil
}

// DWIMCandidates returns Git's six shorthand expansion candidates in exact
// precedence order:
//  0. `<name>`
//  1. `refs/<name>`
//  2. `refs/tags/<name>`
//  3. `refs/heads/<name>`
//  4. `refs/remotes/<name>`
//  5. `refs/remotes/<name>/HEAD`
func DWIMCandidates(shorthand string) [6]string {
	return [6]string{
		shorthand,
		"refs/" + shorthand,
		"refs/tags/" + shorthand,
		"refs/heads/" + shorthand,
		"refs/remotes/" + shorthand,
		"refs/remotes/" + shorthand + "/HEAD",
	}
}

func dwimCandidates(shorthand string) [6]string {
	return DWIMCandidates(shorthand)
}

func (s Spec) mapQualifiedFetchDestinationSources(localRef string) []string {
	if s.Negative() || s.Mode() != ModeFetch {
		return nil
	}
	switch s.DestinationKind() {
	case DestPattern:
		sp, okS := s.SourcePattern()
		dp, okD := s.DestinationPattern()
		if !okS || !okD {
			return nil
		}
		primaryPrefix := strings.TrimSuffix(QualifyFetchDestinationString(dp.Prefix+"*"), "*")
		candPrefixes := []string{primaryPrefix}
		if dp.Prefix == "" && (sp.Prefix == "" || sp.Prefix == "refs/") {
			candPrefixes = append(candPrefixes, "refs/", "")
		}
		var out []string
		for _, pref := range candPrefixes {
			qualDst := WildcardPattern{Prefix: pref, Suffix: dp.Suffix}
			capStr, ok := qualDst.Match(localRef)
			if !ok {
				continue
			}
			expDst := dp.Expand(capStr)
			if expDst == "" || QualifyFetchDestinationString(expDst) != localRef {
				continue
			}
			src := sp.Expand(capStr)
			if !slices.Contains(out, src) {
				out = append(out, src)
			}
		}
		return out
	case DestName:
		if s.SourceKind() != SourceName {
			return nil
		}
		if QualifyFetchDestinationString(s.Destination()) == localRef {
			return []string{s.Source()}
		}
	}
	return nil
}

// MapQualifiedFetchDestinationToSource maps a qualified local reference name
// `localRef` (such as `refs/remotes/origin/main` or `refs/heads/main-local`) in
// reverse through a positive fetch [Spec], qualifying shorthand fetch
// destinations such as `remotes/origin/*`, `*-local`, or `main` consistently
// with [QualifyFetchDestination].
func (s Spec) MapQualifiedFetchDestinationToSource(localRef string) (string, bool) {
	srcs := s.mapQualifiedFetchDestinationSources(localRef)
	if len(srcs) == 0 {
		return "", false
	}
	return srcs[0], true
}

// MapFetch performs pure fetch refspec selection, negative-refspec exclusion,
// shorthand/wildcard expansion, symbolic-destination skipping on wildcards, and
// destination conflict coalescing.
func MapFetch(ctx context.Context, req FetchMapRequest) ([]FetchCandidate, error) {
	if ctx == nil {
		panic("refspec: nil context.Context in MapFetch is misuse")
	}
	for _, s := range req.Specs {
		if s.Mode() != ModeFetch {
			return nil, &InvalidRefspecError{
				Raw:    s.Provenance(),
				Mode:   s.Mode(),
				Field:  "Mode",
				Reason: "MapFetch requires ModeFetch specs",
			}
		}
	}
	activeFmt, err := validateListedRefFormats(ModeFetch, req.Format, req.Specs, req.RemoteRefs, req.LocalRefs)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	remoteByName := make(map[string]ListedRef, len(req.RemoteRefs))
	var nonPeeledRemote []ListedRef
	for _, r := range req.RemoteRefs {
		if r.IsPeeledEntry || strings.HasSuffix(r.Name, "^{}") {
			continue
		}
		if _, dup := remoteByName[r.Name]; !dup {
			remoteByName[r.Name] = r
			nonPeeledRemote = append(nonPeeledRemote, r)
		}
	}

	localSymbolic := make(map[string]bool)
	for _, lr := range req.LocalRefs {
		if lr.SymrefTarget != "" {
			localSymbolic[lr.Name] = true
		}
	}

	var rawCandidates []FetchCandidate
	for _, s := range req.Specs {
		if s.Negative() {
			continue
		}
		prov := s.Provenance()

		switch s.SourceKind() {
		case SourceObjectID:
			id, _ := s.ExactObjectID()
			if !id.IsSet() || id.IsNull() || (activeFmt != 0 && id.Format() != activeFmt) {
				return nil, &InvalidRefspecError{
					Mode:   ModeFetch,
					Raw:    prov,
					Field:  "SourceID",
					Reason: "fetch SourceObjectID requires a non-null ID matching request format",
				}
			}
			cand := FetchCandidate{
				SourceName:      id.String(),
				SourceID:        id,
				ExactObjectID:   true,
				Force:           s.Force(),
				ExplicitOperand: req.ExplicitOperands,
				Provenance:      []string{prov},
			}
			if s.DestinationKind() == DestName {
				dstName, err := QualifyFetchDestination(ctx, s.Destination(), req.Validator)
				if err != nil {
					return nil, err
				}
				cand.Destination = dstName
			}
			rawCandidates = append(rawCandidates, cand)

		case SourceName:
			matched, ok := matchFetchExplicitSource(s.Source(), remoteByName)
			if !ok {
				return nil, &InvalidRemotePlanError{
					Mode:   ModeFetch,
					Spec:   prov,
					Source: s.Source(),
					Reason: fmt.Sprintf("couldn't find remote ref %s", s.Source()),
				}
			}
			if IsExcludedByNegative(req.Specs, matched.Name) {
				continue
			}
			cand := FetchCandidate{
				SourceName:      matched.Name,
				SourceID:        matched.ID,
				Force:           s.Force(),
				ExplicitOperand: req.ExplicitOperands,
				Provenance:      []string{prov},
			}
			if s.DestinationKind() == DestName {
				dstName, err := QualifyFetchDestination(ctx, s.Destination(), req.Validator)
				if err != nil {
					return nil, err
				}
				cand.Destination = dstName
			}
			rawCandidates = append(rawCandidates, cand)

		case SourcePattern:
			srcPat, _ := s.SourcePattern()
			dstPat, _ := s.DestinationPattern()
			for _, rr := range nonPeeledRemote {
				capStr, ok := srcPat.Match(rr.Name)
				if !ok {
					continue
				}
				if IsExcludedByNegative(req.Specs, rr.Name) {
					continue
				}
				expandedDst := dstPat.Expand(capStr)
				dstName, err := QualifyFetchDestination(ctx, expandedDst, req.Validator)
				if err != nil {
					return nil, err
				}
				// omit wildcard candidate whose expanded destination names an existing local
				// symbolic reference!
				if localSymbolic[dstName.String()] {
					continue
				}
				rawCandidates = append(rawCandidates, FetchCandidate{
					SourceName:      rr.Name,
					SourceID:        rr.ID,
					Destination:     dstName,
					Force:           s.Force(),
					ExplicitOperand: req.ExplicitOperands,
					Provenance:      []string{prov},
				})
			}
		}
	}

	return coalesceFetchCandidates(rawCandidates)
}

func matchFetchExplicitSource(src string, remoteByName map[string]ListedRef) (ListedRef, bool) {
	for _, cand := range dwimCandidates(src) {
		if r, ok := remoteByName[cand]; ok {
			return r, true
		}
	}
	return ListedRef{}, false
}

func coalesceFetchCandidates(cands []FetchCandidate) ([]FetchCandidate, error) {
	var out []FetchCandidate
	byDestIdx := make(map[reference.Name]int)

	for _, c := range cands {
		if c.Destination.IsZero() {
			out = append(out, c)
			continue
		}
		if prevIdx, exists := byDestIdx[c.Destination]; exists {
			prev := &out[prevIdx]
			if prev.SourceID != c.SourceID {
				return nil, &InvalidRemotePlanError{
					Mode:        ModeFetch,
					Source:      c.SourceName,
					Destination: c.Destination.String(),
					Reason:      fmt.Sprintf("conflicting fetch updates to %s (%s vs %s)", c.Destination, prev.SourceID, c.SourceID),
				}
			}
			prev.Force = prev.Force || c.Force
			prev.ExplicitOperand = prev.ExplicitOperand || c.ExplicitOperand
			for _, p := range c.Provenance {
				if !slices.Contains(prev.Provenance, p) {
					prev.Provenance = append(prev.Provenance, p)
				}
			}
			continue
		}
		byDestIdx[c.Destination] = len(out)
		out = append(out, c)
	}
	return out, nil
}

// PruneCandidate describes a local tracking reference selected for deletion by
// `fetch --prune`.
type PruneCandidate struct {
	LocalRef     reference.Name
	LocalID      object.ID
	RemoteSource string
	Provenance   string
}

// PlanFetchPrune computes local references covered by positive fetch mappings
// in `specs` whose corresponding non-excluded remote source is absent,
// qualifying shorthand fetch destinations and checking DWIM shorthand source
// candidates while skipping symbolic local references.
func PlanFetchPrune(specs []Spec, remoteRefs []ListedRef, localRefs []ListedRef) []PruneCandidate {
	remotePresent := make(map[string]bool, len(remoteRefs))
	for _, rr := range remoteRefs {
		if rr.IsPeeledEntry || strings.HasSuffix(rr.Name, "^{}") {
			continue
		}
		if !IsExcludedByNegative(specs, rr.Name) {
			remotePresent[rr.Name] = true
		}
	}
	remoteHasSource := func(src string) bool {
		if remotePresent[src] {
			return true
		}
		if src == "HEAD" || strings.HasPrefix(src, "refs/") {
			return false
		}
		for _, cand := range DWIMCandidates(src) {
			if remotePresent[cand] {
				return true
			}
		}
		return false
	}

	var out []PruneCandidate
	seen := make(map[string]bool)
	for _, lr := range localRefs {
		if lr.SymrefTarget != "" || lr.IsPeeledEntry || strings.HasSuffix(lr.Name, "^{}") {
			continue
		}
		if seen[lr.Name] {
			continue
		}
		var mappedSources []string
		var firstProv string
		excluded := false
		for _, s := range specs {
			if s.Negative() || s.Mode() != ModeFetch {
				continue
			}
			remoteSrcs := s.mapQualifiedFetchDestinationSources(lr.Name)
			if len(remoteSrcs) == 0 {
				continue
			}
			for _, remoteSrc := range remoteSrcs {
				if IsExcludedByNegative(specs, remoteSrc) {
					excluded = true
					break
				}
				if firstProv == "" {
					firstProv = s.Provenance()
				}
				mappedSources = append(mappedSources, remoteSrc)
			}
			if excluded {
				break
			}
		}
		if excluded || len(mappedSources) == 0 {
			continue
		}
		stale := true
		for _, src := range mappedSources {
			if remoteHasSource(src) {
				stale = false
				break
			}
		}
		if stale {
			if rn, err := reference.NewName(lr.Name); err == nil {
				seen[lr.Name] = true
				out = append(out, PruneCandidate{
					LocalRef:     rn,
					LocalID:      lr.ID,
					RemoteSource: mappedSources[0],
					Provenance:   firstProv,
				})
			}
		}
	}
	return out
}

// MapPush performs pure push refspec selection, negative-refspec exclusion,
// strong/weak shorthand resolution, destination inference, matching-branch
// intersection, and destination conflict coalescing.
func MapPush(ctx context.Context, req PushMapRequest) ([]PushCandidate, error) {
	if ctx == nil {
		panic("refspec: nil context.Context in MapPush is misuse")
	}
	for _, s := range req.Specs {
		if s.Mode() != ModePush {
			return nil, &InvalidRefspecError{
				Raw:    s.Provenance(),
				Mode:   s.Mode(),
				Field:  "Mode",
				Reason: "MapPush requires ModePush specs",
			}
		}
	}
	activeFmt, err := validateListedRefFormats(ModePush, req.Format, req.Specs, req.LocalRefs, req.RemoteRefs)
	if err != nil {
		return nil, err
	}
	for expr, id := range req.ResolvedExpressions {
		if !id.IsSet() {
			continue
		}
		if id.IsNull() {
			return nil, &InvalidRefspecError{
				Raw:    expr,
				Mode:   ModePush,
				Field:  "ResolvedExpressions",
				Reason: "resolved push source expression requires a non-null ID",
			}
		}
		if activeFmt != 0 && id.Format() != activeFmt {
			return nil, &InvalidRefspecError{
				Raw:    expr,
				Mode:   ModePush,
				Field:  "ResolvedExpressions",
				Reason: fmt.Sprintf("resolved expression ID format %s does not match expected %s", id.Format(), activeFmt),
			}
		}
		activeFmt = id.Format()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	localByName := make(map[string]ListedRef, len(req.LocalRefs))
	var nonPeeledLocal []ListedRef
	for _, lr := range req.LocalRefs {
		if lr.IsPeeledEntry || strings.HasSuffix(lr.Name, "^{}") {
			continue
		}
		if _, dup := localByName[lr.Name]; !dup {
			localByName[lr.Name] = lr
			nonPeeledLocal = append(nonPeeledLocal, lr)
		}
	}

	remoteByName := make(map[string]ListedRef, len(req.RemoteRefs))
	for _, rr := range req.RemoteRefs {
		if rr.IsPeeledEntry || strings.HasSuffix(rr.Name, "^{}") || rr.Name == "HEAD" {
			continue
		}
		if _, dup := remoteByName[rr.Name]; !dup {
			remoteByName[rr.Name] = rr
		}
	}

	var rawCandidates []PushCandidate
	for _, s := range req.Specs {
		if s.Negative() {
			continue
		}
		prov := s.Provenance()

		switch s.SourceKind() {
		case SourceMatching:
			// `:` or `+:`: match branches under `refs/heads/` existing on BOTH sides!
			for _, lr := range nonPeeledLocal {
				if !strings.HasPrefix(lr.Name, "refs/heads/") {
					continue
				}
				if IsExcludedByNegative(req.Specs, lr.Name) {
					continue
				}
				if _, ok := remoteByName[lr.Name]; !ok {
					continue
				}
				resolvedLR, ok, dErr := resolveScannedLocalRef(lr, localByName, prov)
				if dErr != nil {
					return nil, dErr
				}
				if !ok {
					continue
				}
				dstName, err := validateMappedRefName(ctx, lr.Name, req.Validator)
				if err != nil {
					return nil, err
				}
				rawCandidates = append(rawCandidates, PushCandidate{
					SourceName:  lr.Name,
					SourceID:    resolvedLR.ID,
					Destination: dstName,
					Force:       s.Force(),
					Provenance:  []string{prov},
				})
			}

		case SourceDelete:
			dstResolved, err := resolvePushDestination(ctx, s.Destination(), "", true, remoteByName, req.Validator, prov)
			if err != nil {
				return nil, err
			}
			rawCandidates = append(rawCandidates, PushCandidate{
				Delete:      true,
				Destination: dstResolved,
				Force:       s.Force(),
				Provenance:  []string{prov},
			})

		case SourcePattern:
			srcPat, _ := s.SourcePattern()
			dstPat, hasDstPat := s.DestinationPattern()
			for _, lr := range nonPeeledLocal {
				capStr, ok := srcPat.Match(lr.Name)
				if !ok {
					continue
				}
				if IsExcludedByNegative(req.Specs, lr.Name) {
					continue
				}
				resolvedLR, okRef, dErr := resolveScannedLocalRef(lr, localByName, prov)
				if dErr != nil {
					return nil, dErr
				}
				if !okRef {
					continue
				}
				expandedDst := lr.Name
				if hasDstPat {
					expandedDst = dstPat.Expand(capStr)
				}
				dstName, err := validateMappedRefName(ctx, expandedDst, req.Validator)
				if err != nil {
					return nil, err
				}
				rawCandidates = append(rawCandidates, PushCandidate{
					SourceName:  lr.Name,
					SourceID:    resolvedLR.ID,
					Destination: dstName,
					Force:       s.Force(),
					Provenance:  []string{prov},
				})
			}

		case SourceObjectID:
			oid, _ := s.ExactObjectID()
			if !oid.IsSet() || oid.IsNull() || (activeFmt != 0 && oid.Format() != activeFmt) {
				return nil, &InvalidRefspecError{
					Mode:   ModePush,
					Raw:    prov,
					Field:  "SourceID",
					Reason: "push SourceObjectID requires a non-null ID matching request format",
				}
			}
			dstResolved, err := resolvePushDestination(ctx, s.Destination(), "", false, remoteByName, req.Validator, prov)
			if err != nil {
				return nil, err
			}
			rawCandidates = append(rawCandidates, PushCandidate{
				SourceID:    oid,
				Destination: dstResolved,
				Force:       s.Force(),
				Provenance:  []string{prov},
			})

		case SourceExpression:
			id, ok := req.ResolvedExpressions[s.Source()]
			if !ok || !id.IsSet() {
				return nil, &InvalidRemotePlanError{
					Mode:   ModePush,
					Spec:   prov,
					Source: s.Source(),
					Reason: fmt.Sprintf("unresolved push source expression %q", s.Source()),
				}
			}
			if id.IsNull() || (activeFmt != 0 && id.Format() != activeFmt) {
				return nil, &InvalidRefspecError{
					Mode:   ModePush,
					Raw:    prov,
					Field:  "ResolvedExpressions",
					Reason: "resolved push source expression requires a non-null ID matching request format",
				}
			}
			dstResolved, err := resolvePushDestination(ctx, s.Destination(), "", false, remoteByName, req.Validator, prov)
			if err != nil {
				return nil, err
			}
			rawCandidates = append(rawCandidates, PushCandidate{
				SourceExpr:  s.Source(),
				SourceID:    id,
				Destination: dstResolved,
				Force:       s.Force(),
				Provenance:  []string{prov},
			})

		case SourceName:
			matchedLocal, foundLocal, ambigErr := matchPushShorthand(s.Source(), localByName, prov)
			if ambigErr != nil {
				return nil, ambigErr
			}
			if !foundLocal {
				// If an explicit destination is supplied and `ResolvedExpressions` resolved
				// `s.Source` (e.g. a hex commit OID or tag-peel expression that also looks like
				// a valid one-level name), accept it!
				if s.DestinationKind() == DestName {
					if exprID, ok := req.ResolvedExpressions[s.Source()]; ok && exprID.IsSet() {
						dstResolved, err := resolvePushDestination(ctx, s.Destination(), "", false, remoteByName, req.Validator, prov)
						if err != nil {
							return nil, err
						}
						rawCandidates = append(rawCandidates, PushCandidate{
							SourceExpr:  s.Source(),
							SourceID:    exprID,
							Destination: dstResolved,
							Force:       s.Force(),
							Provenance:  []string{prov},
						})
						continue
					}
				}
				return nil, &InvalidRemotePlanError{
					Mode:   ModePush,
					Spec:   prov,
					Source: s.Source(),
					Reason: fmt.Sprintf("src refspec %s does not match any", s.Source()),
				}
			}

			// Dereference symbolic local ref to its final target ref name.
			derefRef, err := derefLocalRef(matchedLocal, localByName, prov)
			if err != nil {
				return nil, err
			}
			if !derefRef.ID.IsSet() {
				return nil, &InvalidRemotePlanError{
					Mode:   ModePush,
					Spec:   prov,
					Source: s.Source(),
					Reason: fmt.Sprintf("local source %s has no resolved object ID", derefRef.Name),
				}
			}
			if IsExcludedByNegative(req.Specs, matchedLocal.Name) || IsExcludedByNegative(req.Specs, derefRef.Name) {
				continue
			}

			var dstName reference.Name
			if s.DestinationKind() == DestOmitted {
				if matchedLocal.SymrefTarget != "" && !strings.HasPrefix(derefRef.Name, "refs/heads/") {
					return nil, &InvalidRemotePlanError{
						Mode:   ModePush,
						Spec:   prov,
						Source: s.Source(),
						Reason: fmt.Sprintf("symbolic source %s resolves to non-branch %s", matchedLocal.Name, derefRef.Name),
					}
				}
				dstName, err = resolvePushDestination(ctx, derefRef.Name, derefRef.Name, false, remoteByName, req.Validator, prov)
				if err != nil {
					return nil, err
				}
			} else {
				dstName, err = resolvePushDestination(ctx, s.Destination(), derefRef.Name, false, remoteByName, req.Validator, prov)
				if err != nil {
					return nil, err
				}
			}

			rawCandidates = append(rawCandidates, PushCandidate{
				SourceName:  derefRef.Name,
				SourceID:    derefRef.ID,
				Destination: dstName,
				Force:       s.Force(),
				Provenance:  []string{prov},
			})
		}
	}

	return coalescePushCandidates(rawCandidates)
}

func resolveScannedLocalRef(lr ListedRef, localByName map[string]ListedRef, prov string) (ListedRef, bool, error) {
	if lr.SymrefTarget == "" {
		if !lr.ID.IsSet() {
			return ListedRef{}, false, nil
		}
		return lr, true, nil
	}
	cur := lr
	for depth := 0; depth < 16; depth++ {
		if cur.SymrefTarget == "" {
			if !cur.ID.IsSet() {
				return ListedRef{}, false, nil
			}
			return cur, true, nil
		}
		next, ok := localByName[cur.SymrefTarget]
		if !ok {
			// Dangling or unborn symbolic ref in wildcard/matching scan is skipped.
			return ListedRef{}, false, nil
		}
		cur = next
	}
	return ListedRef{}, false, &InvalidRemotePlanError{
		Mode:   ModePush,
		Spec:   prov,
		Source: lr.Name,
		Reason: "symbolic reference cycle in local push source",
	}
}

func derefLocalRef(start ListedRef, localByName map[string]ListedRef, prov string) (ListedRef, error) {
	cur := start
	for depth := 0; depth < 16; depth++ {
		if cur.SymrefTarget == "" {
			return cur, nil
		}
		next, ok := localByName[cur.SymrefTarget]
		if !ok {
			return ListedRef{}, &InvalidRemotePlanError{
				Mode:   ModePush,
				Spec:   prov,
				Source: start.Name,
				Reason: fmt.Sprintf("symbolic ref %s points to unborn or missing %s", cur.Name, cur.SymrefTarget),
			}
		}
		cur = next
	}
	return ListedRef{}, &InvalidRemotePlanError{
		Mode:   ModePush,
		Spec:   prov,
		Source: start.Name,
		Reason: "symbolic reference cycle in local push source",
	}
}

// matchPushShorthand implements Git's strong vs. weak shorthand matching:
// matches outside `refs/heads/` and `refs/tags/` that were NOT spelled in full
// (`refs/...`) or from the top level beneath `refs/` (e.g. `remotes/...`
// matching `refs/remotes/...`) are weak; a unique strong match beats weak
// matches, while >=2 strong matches (or >=2 weak matches with 0 strong matches)
// fail with [*InvalidRemotePlanError].
func matchPushShorthand(shorthand string, byName map[string]ListedRef, prov string) (ListedRef, bool, error) {
	cands := dwimCandidates(shorthand)
	var strong []ListedRef
	var weak []ListedRef
	seen := make(map[string]bool)

	for idx, candName := range cands {
		ref, ok := byName[candName]
		if !ok || seen[ref.Name] {
			continue
		}
		seen[ref.Name] = true
		isStrong := idx == 0 || idx == 1 ||
			strings.HasPrefix(ref.Name, "refs/heads/") ||
			strings.HasPrefix(ref.Name, "refs/tags/")
		if isStrong {
			strong = append(strong, ref)
		} else {
			weak = append(weak, ref)
		}
	}

	if len(strong) == 1 {
		return strong[0], true, nil
	}
	if len(strong) > 1 {
		return ListedRef{}, false, &InvalidRemotePlanError{
			Mode:   ModePush,
			Spec:   prov,
			Source: shorthand,
			Reason: fmt.Sprintf("src refspec %s matches more than one", shorthand),
		}
	}
	if len(weak) == 1 {
		return weak[0], true, nil
	}
	if len(weak) > 1 {
		return ListedRef{}, false, &InvalidRemotePlanError{
			Mode:   ModePush,
			Spec:   prov,
			Source: shorthand,
			Reason: fmt.Sprintf("src refspec %s matches more than one", shorthand),
		}
	}
	return ListedRef{}, false, nil
}

func resolvePushDestination(
	ctx context.Context,
	dst string,
	resolvedLocalSrc string,
	isDelete bool,
	remoteByName map[string]ListedRef,
	validator reference.Validator,
	prov string,
) (reference.Name, error) {
	matchedRemote, foundRemote, ambigErr := matchPushShorthand(dst, remoteByName, prov)
	if ambigErr != nil {
		ambigErrCopy := *ambigErr.(*InvalidRemotePlanError)
		ambigErrCopy.Destination = dst
		ambigErrCopy.Reason = fmt.Sprintf("dst refspec %s matches more than one", dst)
		return reference.Name{}, &ambigErrCopy
	}
	if foundRemote {
		return validateMappedRefName(ctx, matchedRemote.Name, validator)
	}

	// Unmatched `<dst>`:
	// - deletion fails!
	// - starting with `refs/` creates `<dst>`
	// - otherwise infer `refs/heads/<dst>` or `refs/tags/<dst>` from `resolvedLocalSrc`!
	if isDelete {
		return reference.Name{}, &InvalidRemotePlanError{
			Mode:        ModePush,
			Spec:        prov,
			Destination: dst,
			Reason:      fmt.Sprintf("unable to delete '%s': remote ref does not exist", dst),
		}
	}
	if strings.HasPrefix(dst, "refs/") {
		return validateMappedRefName(ctx, dst, validator)
	}
	switch {
	case strings.HasPrefix(resolvedLocalSrc, "refs/heads/"):
		return validateMappedRefName(ctx, "refs/heads/"+dst, validator)
	case strings.HasPrefix(resolvedLocalSrc, "refs/tags/"):
		return validateMappedRefName(ctx, "refs/tags/"+dst, validator)
	default:
		return reference.Name{}, &InvalidRemotePlanError{
			Mode:        ModePush,
			Spec:        prov,
			Destination: dst,
			Reason:      fmt.Sprintf("unable to resolve unqualified destination %q without branch or tag source", dst),
		}
	}
}

func coalescePushCandidates(cands []PushCandidate) ([]PushCandidate, error) {
	var out []PushCandidate
	byDestIdx := make(map[reference.Name]int)

	for _, c := range cands {
		if prevIdx, exists := byDestIdx[c.Destination]; exists {
			prev := &out[prevIdx]
			if prev.Delete != c.Delete || prev.SourceID != c.SourceID {
				return nil, &InvalidRemotePlanError{
					Mode:        ModePush,
					Destination: c.Destination.String(),
					Reason:      fmt.Sprintf("conflicting push updates to %s", c.Destination),
				}
			}
			prev.Force = prev.Force || c.Force
			for _, p := range c.Provenance {
				if !slices.Contains(prev.Provenance, p) {
					prev.Provenance = append(prev.Provenance, p)
				}
			}
			continue
		}
		byDestIdx[c.Destination] = len(out)
		out = append(out, c)
	}
	return out, nil
}
