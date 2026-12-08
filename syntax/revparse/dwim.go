package revparse

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
)

const (
	hexAlphabet          = "0123456789abcdef"
	maxReaderGraphVisits = 1024
)

func hasTrackingSource(src revision.TrackingSource) bool {
	if src == nil {
		return false
	}
	if fn, ok := src.(revision.TrackingSourceFunc); ok && fn == nil {
		return false
	}
	return true
}

func hasPrefixCapability(r object.Reader) bool {
	budget := maxReaderGraphVisits
	return hasPrefixCapabilityBounded(r, 0, &budget)
}

func interceptedUnrestrictedCaps(cur any) []any {
	if gci, ok := cur.(object.GuardedCapabilityInterceptor); ok {
		guarded := gci.GuardedInterceptedCapabilities()
		out := make([]any, 0, len(guarded))
		for _, gc := range guarded {
			val, mask := object.UnwrapGuardedCapability(gc)
			if val == nil || mask&object.RestrictAll != 0 {
				continue
			}
			out = append(out, val)
		}
		return out
	}
	if ci, ok := cur.(object.CapabilityInterceptor); ok {
		raw := ci.InterceptedCapabilities()
		out := make([]any, 0, len(raw))
		for _, capVal := range raw {
			val, mask := object.UnwrapGuardedCapability(capVal)
			if val == nil || mask&object.RestrictAll != 0 {
				continue
			}
			out = append(out, val)
		}
		return out
	}
	return nil
}

func restrictsAllObjectCaps(cur any) bool {
	if cr, ok := cur.(object.CapabilityRestrictor); ok {
		return cr.CapabilityRestrictions()&object.RestrictAll != 0
	}
	return false
}

func capValHasPrefixCapability(capVal any) bool {
	if capVal == nil {
		return false
	}
	if _, isReplace := capVal.(*replace.Reader); !isReplace {
		_, hasPR := capVal.(object.PrefixResolver)
		_, hasSC := capVal.(object.Scanner)
		return hasPR || hasSC
	}
	cur := any(object.UnwrapStore(capVal))
	for range 64 {
		if cur == nil {
			return false
		}
		if _, isReplace := cur.(*replace.Reader); !isReplace {
			if _, ok := cur.(object.PrefixResolver); ok {
				return true
			}
			if _, ok := cur.(object.Scanner); ok {
				return true
			}
		}
		for _, subCap := range interceptedUnrestrictedCaps(cur) {
			if _, isSubReplace := subCap.(*replace.Reader); isSubReplace {
				continue
			}
			if _, ok := subCap.(object.PrefixResolver); ok {
				return true
			}
			if _, ok := subCap.(object.Scanner); ok {
				return true
			}
		}
		if restrictsAllObjectCaps(cur) {
			return false
		}
		if au, ok := cur.(object.AnyUnwrapper); ok {
			if next := au.UnwrapDecorator(); next != nil {
				cur = next
				continue
			}
		}
		if next := object.UnwrapStore(cur); next != nil {
			cur = next
			continue
		}
		return false
	}
	return false
}

func hasPrefixCapabilityBounded(cur any, depth int, budget *int) bool {
	if cur == nil || depth > 64 || *budget <= 0 {
		return false
	}
	*budget--
	for _, capVal := range interceptedUnrestrictedCaps(cur) {
		if capValHasPrefixCapability(capVal) {
			return true
		}
	}
	if _, isReplace := cur.(*replace.Reader); !isReplace {
		if _, ok := cur.(object.PrefixResolver); ok {
			return true
		}
		if _, ok := cur.(object.Scanner); ok {
			return true
		}
	}
	if restrictsAllObjectCaps(cur) {
		return false
	}
	if _, ok := cur.(object.ContextMemberReaderProvider); ok {
		return true
	}
	if mr, ok := cur.(object.MemberReaderProvider); ok {
		for _, m := range mr.MemberReaders() {
			if hasPrefixCapabilityBounded(m, depth+1, budget) {
				return true
			}
		}
		return false
	}
	if au, ok := cur.(object.AnyUnwrapper); ok {
		if next := au.UnwrapDecorator(); next != nil {
			return hasPrefixCapabilityBounded(next, depth+1, budget)
		}
	}
	if next := object.UnwrapStore(cur); next != nil {
		return hasPrefixCapabilityBounded(next, depth+1, budget)
	}
	return false
}

func collectPrefixIDs(
	ctx context.Context,
	cur any,
	format object.Format,
	normPrefix string,
	seen map[object.ID]struct{},
	depth int,
	budget *int,
) (bool, error) {
	if cur == nil || depth > 64 || *budget <= 0 {
		return false, nil
	}
	*budget--
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if caps := interceptedUnrestrictedCaps(cur); len(caps) > 0 {
		for _, capVal := range caps {
			if pr, ok := capVal.(object.PrefixResolver); ok && pr != nil {
				err := collectFromPrefixResolver(ctx, pr, format, normPrefix, seen)
				if err == nil {
					return true, nil
				}
				if !errors.Is(err, object.ErrCapabilityUnavailable) {
					return true, err
				}
			}
		}
		for _, capVal := range caps {
			if sc, ok := capVal.(object.Scanner); ok && sc != nil {
				err := sc.Each(ctx, func(id object.ID) error {
					if object.MatchesPrefix(id, normPrefix) {
						seen[id] = struct{}{}
					}
					return nil
				})
				if err == nil {
					return true, nil
				}
				if !errors.Is(err, object.ErrCapabilityUnavailable) {
					return true, err
				}
			}
		}
	}
	if !restrictsAllObjectCaps(cur) {
		if cmr, ok := cur.(object.ContextMemberReaderProvider); ok {
			members, err := cmr.MemberReadersContext(ctx)
			if err != nil {
				return true, err
			}
			anyCap := false
			for _, m := range members {
				okCap, mErr := collectPrefixIDs(ctx, m, format, normPrefix, seen, depth+1, budget)
				if mErr != nil {
					return true, mErr
				}
				if okCap {
					anyCap = true
				}
			}
			return anyCap, nil
		}
		if mr, ok := cur.(object.MemberReaderProvider); ok {
			anyCap := false
			for _, m := range mr.MemberReaders() {
				okCap, mErr := collectPrefixIDs(ctx, m, format, normPrefix, seen, depth+1, budget)
				if mErr != nil {
					return true, mErr
				}
				if okCap {
					anyCap = true
				}
			}
			return anyCap, nil
		}
	}
	if pr, ok := cur.(object.PrefixResolver); ok && pr != nil {
		err := collectFromPrefixResolver(ctx, pr, format, normPrefix, seen)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, object.ErrCapabilityUnavailable) {
			return true, err
		}
	}
	if sc, ok := cur.(object.Scanner); ok && sc != nil {
		err := sc.Each(ctx, func(id object.ID) error {
			if object.MatchesPrefix(id, normPrefix) {
				seen[id] = struct{}{}
			}
			return nil
		})
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, object.ErrCapabilityUnavailable) {
			return true, err
		}
	}
	if restrictsAllObjectCaps(cur) {
		return false, nil
	}
	if au, ok := cur.(object.AnyUnwrapper); ok {
		if next := au.UnwrapDecorator(); next != nil {
			return collectPrefixIDs(ctx, next, format, normPrefix, seen, depth+1, budget)
		}
	}
	if next := object.UnwrapStore(cur); next != nil {
		return collectPrefixIDs(ctx, next, format, normPrefix, seen, depth+1, budget)
	}
	return false, nil
}

func collectFromPrefixResolver(
	ctx context.Context,
	pr object.PrefixResolver,
	format object.Format,
	curPrefix string,
	seen map[object.ID]struct{},
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id, err := pr.ResolvePrefix(ctx, curPrefix)
	if err == nil {
		if id.IsSet() && !id.IsNull() {
			seen[id] = struct{}{}
		}
		return nil
	}
	if errors.Is(err, object.ErrNotFound) {
		return nil
	}
	if !errors.Is(err, object.ErrAmbiguousPrefix) {
		return err
	}
	if len(curPrefix) >= format.HexSize() {
		var amb *object.AmbiguousPrefixError
		if errors.As(err, &amb) {
			for _, cand := range amb.Candidates {
				if cand.IsSet() && !cand.IsNull() {
					seen[cand] = struct{}{}
				}
			}
			return nil
		}
		return err
	}
	buf := make([]byte, len(curPrefix)+1)
	copy(buf, curPrefix)
	for i := 0; i < len(hexAlphabet); i++ {
		buf[len(curPrefix)] = hexAlphabet[i]
		if err := collectFromPrefixResolver(ctx, pr, format, string(buf), seen); err != nil {
			return err
		}
	}
	return nil
}

func collectPrefixCandidates(
	ctx context.Context,
	objs object.Reader,
	format object.Format,
	normPrefix string,
	exprStr, operandStr string,
) ([]revision.AmbiguousCandidate, error) {
	if len(normPrefix) < object.MinAbbrevLen || len(normPrefix) > format.HexSize() {
		return nil, nil
	}
	seen := make(map[object.ID]struct{})
	budget := maxReaderGraphVisits
	hasCap, err := collectPrefixIDs(ctx, objs, format, normPrefix, seen, 0, &budget)
	if err != nil {
		return nil, err
	}
	if !hasCap {
		return nil, &revision.MissingDependencyError{
			Expression: exprStr,
			Operand:    operandStr,
			Form:       "short-id",
			Dependency: "Objects",
		}
	}
	if len(seen) == 0 {
		return nil, nil
	}
	ids := make([]object.ID, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	object.SortIDs(ids)

	out := make([]revision.AmbiguousCandidate, 0, len(ids))
	for _, id := range ids {
		obj, oErr := objs.Object(ctx, id)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) {
				continue
			}
			return nil, object.AttachSourceErrorID(id, oErr)
		}
		out = append(out, revision.AmbiguousCandidate{
			ID:   id,
			Kind: obj.Kind(),
		})
	}
	return revision.SortAmbiguousCandidates(out), nil
}

func satisfiesDisambiguationHint(
	ctx context.Context,
	objs object.Reader,
	cand revision.AmbiguousCandidate,
	hint revision.DisambiguationHint,
) (bool, error) {
	switch hint {
	case revision.HintNone:
		return false, nil
	case revision.HintCommit:
		return cand.Kind == object.KindCommit, nil
	case revision.HintTree:
		return cand.Kind == object.KindTree, nil
	case revision.HintBlob:
		return cand.Kind == object.KindBlob, nil
	case revision.HintCommittish:
		if cand.Kind == object.KindCommit {
			return true, nil
		}
		if cand.Kind != object.KindTag {
			return false, nil
		}
		obj, err := objs.Object(ctx, cand.ID)
		if err != nil {
			return false, object.AttachSourceErrorID(cand.ID, err)
		}
		bound := object.BindReader(obj, objs)
		peeled, pErr := revision.PeelNonTag(ctx, bound)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, revision.ErrGraphCycle) {
				return false, nil
			}
			var prom interface{ IsPromised() bool }
			if errors.As(pErr, &prom) && prom.IsPromised() {
				return false, nil
			}
			return false, pErr
		}
		return peeled.Kind() == object.KindCommit, nil
	case revision.HintTreeish:
		if cand.Kind == object.KindTree || cand.Kind == object.KindCommit {
			return true, nil
		}
		if cand.Kind != object.KindTag {
			return false, nil
		}
		obj, err := objs.Object(ctx, cand.ID)
		if err != nil {
			return false, object.AttachSourceErrorID(cand.ID, err)
		}
		bound := object.BindReader(obj, objs)
		peeled, pErr := revision.PeelNonTag(ctx, bound)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, revision.ErrGraphCycle) {
				return false, nil
			}
			var prom interface{ IsPromised() bool }
			if errors.As(pErr, &prom) && prom.IsPromised() {
				return false, nil
			}
			return false, pErr
		}
		return peeled.Kind() == object.KindTree || peeled.Kind() == object.KindCommit, nil
	default:
		return false, nil
	}
}

// resolveShortPrefix resolves normPrefix against objs under hint. A unique
// candidate wins without applying hint; multiple candidates are filtered by
// hint, failing with [*revision.AmbiguousIDError] when zero or two-or-more
// candidates satisfy hint.
func resolveShortPrefix(
	ctx context.Context,
	objs object.Reader,
	format object.Format,
	normPrefix string,
	hint revision.DisambiguationHint,
	exprStr, operandStr string,
) (object.ID, error) {
	all, err := collectPrefixCandidates(ctx, objs, format, normPrefix, exprStr, operandStr)
	if err != nil {
		return object.ID{}, err
	}
	if len(all) == 0 {
		return object.ID{}, &revision.UnknownRevisionError{
			Expression: exprStr,
			Operand:    operandStr,
			Form:       "short-id",
			Reason:     "no object matches prefix",
		}
	}
	if len(all) == 1 {
		return all[0].ID, nil
	}
	if hint == revision.HintNone {
		return object.ID{}, &revision.AmbiguousIDError{
			Expression: exprStr,
			Operand:    operandStr,
			Prefix:     normPrefix,
			Candidates: all,
		}
	}

	var matched []revision.AmbiguousCandidate
	for _, c := range all {
		ok, hErr := satisfiesDisambiguationHint(ctx, objs, c, hint)
		if hErr != nil {
			return object.ID{}, hErr
		}
		if ok {
			matched = append(matched, c)
		}
	}
	if len(matched) == 1 {
		return matched[0].ID, nil
	}
	if len(matched) >= 2 {
		return object.ID{}, &revision.AmbiguousIDError{
			Expression: exprStr,
			Operand:    operandStr,
			Prefix:     normPrefix,
			Candidates: revision.SortAmbiguousCandidates(matched),
		}
	}
	return object.ID{}, &revision.AmbiguousIDError{
		Expression: exprStr,
		Operand:    operandStr,
		Prefix:     normPrefix,
		Candidates: all,
	}
}

type refCandidateMatch struct {
	candName     reference.Name
	resolvedName reference.Name
	id           object.ID
}

func resolveDirectRef(
	ctx context.Context,
	refs reference.Reader,
	name reference.Name,
	exprStr, operandStr string,
) (ObjectResult, error) {
	res, err := reference.Resolve(ctx, refs, name)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: exprStr,
				Operand:    operandStr,
				Form:       name.String(),
				Reason:     "reference does not exist",
			}
		}
		return ObjectResult{}, err
	}
	if res.Unborn || !res.ID.IsSet() || res.ID.IsNull() {
		return ObjectResult{}, &revision.UnknownRevisionError{
			Expression: exprStr,
			Operand:    operandStr,
			Form:       name.String(),
			Reason:     "reference is unborn",
		}
	}
	return ObjectResult{
		ID:                res.ID,
		MatchedReference:  name,
		ResolvedReference: res.Name,
	}, nil
}

func probeSixRuleRefs(
	ctx context.Context,
	refs reference.Reader,
	opNames OperationNameSource,
	raw string,
	allowed revision.FormCategory,
) (matches []refCandidateMatch, refusedCats revision.FormCategory, err error) {
	if raw == "" || isAmbiguousRefPath(raw) {
		return nil, 0, nil
	}
	for rule := 0; rule < numRefExpansionRules; rule++ {
		candStr := expandRefRule(rule, raw)

		var ruleCat revision.FormCategory
		eligible := false
		isOp := false

		if rule == 0 {
			if isOperationSpelling(raw) {
				ruleCat = revision.FormSpecialName
				eligible = true
				isOp = true
			} else if refpolicy.IsRootName(raw) {
				ruleCat = revision.FormSpecialName
				eligible = true
			} else if refpolicy.IsValidNativeRefSyntax(raw, true) {
				ruleCat = revision.FormReferenceName
				eligible = true
			}
		} else {
			ruleCat = revision.FormReferenceName
			eligible = refpolicy.IsValidRefName(candStr)
		}
		if !eligible {
			continue
		}

		if !allowed.Has(ruleCat) {
			refusedCats |= ruleCat
			continue
		}

		if isOp {
			if !hasOperationNameSource(opNames) {
				continue
			}
			op := OperationFetchHead
			if raw == "MERGE_HEAD" {
				op = OperationMergeHead
			}
			id, ok := opNames.LookupOperationName(op)
			if ok && id.IsSet() && !id.IsNull() {
				matches = append(matches, refCandidateMatch{id: id})
			}
			continue
		}

		candName, nErr := reference.NewName(candStr)
		if nErr != nil {
			continue
		}
		if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, candName, reference.ValidatorOf(refs)); vErr != nil {
			if errors.Is(vErr, reference.ErrInvalidName) {
				continue
			}
			return nil, 0, vErr
		}
		res, rErr := reference.Resolve(ctx, refs, candName)
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) {
				continue
			}
			return nil, 0, rErr
		}
		if res.Unborn || !res.ID.IsSet() || res.ID.IsNull() {
			continue
		}
		matches = append(matches, refCandidateMatch{
			candName:     candName,
			resolvedName: res.Name,
			id:           res.ID,
		})
	}
	return matches, refusedCats, nil
}

func (ec *evalContext) evalAmbiguous(
	ctx context.Context,
	n *singleNode,
	hint revision.DisambiguationHint,
) (ObjectResult, error) {
	allowed := ec.opts.AllowedForms
	var refusedCats revision.FormCategory

	// 1. Full hexadecimal ID.
	if n.hasFullID {
		if allowed.Has(revision.FormFullID) {
			out := ObjectResult{ID: n.fullID}
			if (n.ambigCats&(revision.FormSpecialName|revision.FormReferenceName)) != 0 &&
				(allowed&(revision.FormSpecialName|revision.FormReferenceName)) != 0 {
				refMatches, _, err := probeSixRuleRefs(ctx, ec.refs, ec.opts.OperationNames, n.spelling, allowed)
				if err != nil {
					return ObjectResult{}, err
				}
				for _, m := range refMatches {
					out.Alternatives = append(out.Alternatives, Alternative{
						Reference:         m.candName,
						ResolvedReference: m.resolvedName,
						ID:                m.id,
					})
				}
			}
			return out, nil
		}
		refusedCats |= revision.FormFullID
	}

	// 2. Six-rule reference lookup.
	if (n.ambigCats & (revision.FormSpecialName | revision.FormReferenceName)) != 0 {
		refMatches, refRefused, err := probeSixRuleRefs(ctx, ec.refs, ec.opts.OperationNames, n.spelling, allowed)
		if err != nil {
			return ObjectResult{}, err
		}
		refusedCats |= refRefused
		if len(refMatches) > 0 {
			winner := refMatches[0]
			out := ObjectResult{
				ID:                winner.id,
				MatchedReference:  winner.candName,
				ResolvedReference: winner.resolvedName,
			}
			for _, m := range refMatches[1:] {
				out.Alternatives = append(out.Alternatives, Alternative{
					Reference:         m.candName,
					ResolvedReference: m.resolvedName,
					ID:                m.id,
				})
			}
			if n.ambigCats.Has(revision.FormShortID) && allowed.Has(revision.FormShortID) {
				pfxCands, pErr := collectPrefixCandidates(ctx, ec.objs, ec.format, strings.ToLower(n.spelling), ec.exprStr, n.operand)
				if pErr != nil {
					return ObjectResult{}, pErr
				}
				for _, c := range pfxCands {
					out.Alternatives = append(out.Alternatives, Alternative{
						ID:             c.ID,
						Kind:           c.Kind,
						IsObjectPrefix: true,
					})
				}
			}
			return out, nil
		}
	}

	// 3. Describe spelling `<ref>-<count>-g<hex>` with commit hint.
	if n.hasDescribe {
		if allowed.Has(revision.FormDescribeSpelling) {
			id, err := resolveShortPrefix(ctx, ec.objs, ec.format, n.describeHex, revision.HintCommit, ec.exprStr, n.operand)
			if err == nil {
				return ObjectResult{ID: id}, nil
			}
			if !errors.Is(err, revision.ErrUnknownRevision) {
				return ObjectResult{}, err
			}
		} else {
			refusedCats |= revision.FormDescribeSpelling
		}
	}

	// 4. Short hexadecimal ID prefix.
	if n.ambigCats.Has(revision.FormShortID) {
		if allowed.Has(revision.FormShortID) {
			id, err := resolveShortPrefix(ctx, ec.objs, ec.format, strings.ToLower(n.spelling), hint, ec.exprStr, n.operand)
			if err == nil {
				return ObjectResult{ID: id}, nil
			}
			if !errors.Is(err, revision.ErrUnknownRevision) {
				return ObjectResult{}, err
			}
		} else {
			refusedCats |= revision.FormShortID
		}
	}

	// 5. Refused fallback vs. unknown revision.
	if refusedCats != 0 {
		return ObjectResult{}, &revision.FormRefusedError{
			Expression: ec.exprStr,
			Operand:    n.operand,
			Form:       n.spelling,
			Categories: refusedCats,
		}
	}
	return ObjectResult{}, &revision.UnknownRevisionError{
		Expression: ec.exprStr,
		Operand:    n.operand,
		Form:       n.spelling,
		Reason:     "revision not found",
	}
}

func extractPriorCheckoutTarget(
	ctx context.Context,
	hist HistorySource,
	n int,
	exprStr, operandStr string,
) (string, error) {
	headName := reference.MustNewName("HEAD")
	entries, err := hist.History(ctx, headName)
	if err != nil {
		return "", err
	}
	remaining := n
	for _, e := range entries {
		msg := strings.TrimSuffix(e.Message, "\n")
		after, ok := strings.CutPrefix(msg, "checkout: moving from ")
		if !ok {
			continue
		}
		toIdx := strings.Index(after, " to ")
		if toIdx <= 0 {
			continue
		}
		remaining--
		if remaining == 0 {
			return after[:toIdx], nil
		}
	}
	return "", &revision.UnknownRevisionError{
		Expression: exprStr,
		Operand:    operandStr,
		Form:       "@{-n}",
		Reason:     "not enough checkout switches in HEAD history",
	}
}

func (ec *evalContext) evalPriorCheckout(ctx context.Context, n *singleNode) (ObjectResult, error) {
	src, err := extractPriorCheckoutTarget(ctx, ec.opts.History, n.priorN, ec.exprStr, n.operand)
	if err != nil {
		return ObjectResult{}, err
	}
	if ec.format.Valid() && len(src) == ec.format.HexSize() && isAllHex(src) {
		if id, pErr := object.ParseID(ec.format, src); pErr == nil {
			return ObjectResult{ID: id}, nil
		}
	}
	if isAmbiguousRefPath(src) {
		return ObjectResult{}, &revision.UnknownRevisionError{
			Expression: ec.exprStr,
			Operand:    n.operand,
			Form:       "@{-n}",
			Reason:     "prior checkout target is not a valid reference path",
		}
	}
	// Resolve recorded name using the full six-rule reference lookup under the
	// caller's allowed categories.
	var opSrc OperationNameSource
	if ec.opts.AllowedForms.Has(revision.FormSpecialName) && hasOperationNameSource(ec.opts.OperationNames) {
		opSrc = ec.opts.OperationNames
	}
	allowedSixRule := ec.opts.AllowedForms & (revision.FormSpecialName | revision.FormReferenceName)
	refMatches, refusedCats, err := probeSixRuleRefs(ctx, ec.refs, opSrc, src, allowedSixRule)
	if err != nil {
		return ObjectResult{}, err
	}
	if len(refMatches) == 0 {
		if refusedCats != 0 {
			return ObjectResult{}, &revision.FormRefusedError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       src,
				Categories: refusedCats,
			}
		}
		return ObjectResult{}, &revision.UnknownRevisionError{
			Expression: ec.exprStr,
			Operand:    n.operand,
			Form:       "@{-n}",
			Reason:     "prior checkout reference does not exist",
		}
	}
	winner := refMatches[0]
	out := ObjectResult{
		ID:                winner.id,
		MatchedReference:  winner.candName,
		ResolvedReference: winner.resolvedName,
	}
	for _, m := range refMatches[1:] {
		out.Alternatives = append(out.Alternatives, Alternative{
			Reference:         m.candName,
			ResolvedReference: m.resolvedName,
			ID:                m.id,
		})
	}
	return out, nil
}

func resolveCurrentBranchShortName(
	ctx context.Context,
	refs reference.Reader,
	exprStr, operandStr string,
) (string, error) {
	headName := reference.MustNewName("HEAD")
	res, err := reference.Resolve(ctx, refs, headName)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return "", &revision.UnknownRevisionError{
				Expression: exprStr,
				Operand:    operandStr,
				Form:       "HEAD",
				Reason:     "HEAD does not exist",
			}
		}
		return "", err
	}
	if len(res.Chain) < 2 {
		return "", &revision.UnknownRevisionError{
			Expression: exprStr,
			Operand:    operandStr,
			Form:       "HEAD",
			Reason:     "HEAD does not point to a branch",
		}
	}
	target := res.Name.String()
	shortBranch, ok := strings.CutPrefix(target, "refs/heads/")
	if !ok || shortBranch == "" {
		return "", &revision.UnknownRevisionError{
			Expression: exprStr,
			Operand:    operandStr,
			Form:       "HEAD",
			Reason:     "HEAD does not point beneath refs/heads/",
		}
	}
	return shortBranch, nil
}

type logCandidateMatch struct {
	candName     reference.Name
	resolvedName reference.Name
	currentID    object.ID
	logName      reference.Name
}

func checkCandidateHistory(
	ctx context.Context,
	hist HistorySource,
	candName, resolvedName reference.Name,
) (reference.Name, bool, error) {
	hasOwn, err := hist.HasHistory(ctx, candName)
	if err != nil {
		if !errors.Is(err, reference.ErrInvalidName) {
			return reference.Name{}, false, err
		}
		hasOwn = false
	}
	if hasOwn {
		return candName, true, nil
	}
	if resolvedName != candName {
		hasTarget, tErr := hist.HasHistory(ctx, resolvedName)
		if tErr != nil {
			if !errors.Is(tErr, reference.ErrInvalidName) {
				return reference.Name{}, false, tErr
			}
			hasTarget = false
		}
		if hasTarget {
			return resolvedName, true, nil
		}
	}
	return reference.Name{}, false, nil
}

func dwimLogSixRule(
	ctx context.Context,
	refs reference.Reader,
	hist HistorySource,
	raw string,
	allowed revision.FormCategory,
) (matches []logCandidateMatch, refusedCats revision.FormCategory, err error) {
	if raw == "" || isAmbiguousRefPath(raw) {
		return nil, 0, nil
	}
	for rule := 0; rule < numRefExpansionRules; rule++ {
		candStr := expandRefRule(rule, raw)
		var ruleCat revision.FormCategory
		eligible := false
		if rule == 0 {
			if isOperationSpelling(raw) {
				continue
			}
			if refpolicy.IsRootName(raw) {
				ruleCat = revision.FormSpecialName
				eligible = true
			} else if refpolicy.IsValidNativeRefSyntax(raw, true) {
				ruleCat = revision.FormReferenceName
				eligible = true
			}
		} else {
			ruleCat = revision.FormReferenceName
			eligible = refpolicy.IsValidRefName(candStr)
		}
		if !eligible {
			continue
		}
		if !allowed.Has(ruleCat) {
			refusedCats |= ruleCat
			continue
		}

		candName, nErr := reference.NewName(candStr)
		if nErr != nil {
			continue
		}
		if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, candName, reference.ValidatorOf(refs)); vErr != nil {
			if errors.Is(vErr, reference.ErrInvalidName) {
				continue
			}
			return nil, 0, vErr
		}
		res, rErr := reference.Resolve(ctx, refs, candName)
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) {
				continue
			}
			return nil, 0, rErr
		}
		if res.Unborn || !res.ID.IsSet() || res.ID.IsNull() {
			continue
		}
		logName, ok, hErr := checkCandidateHistory(ctx, hist, candName, res.Name)
		if hErr != nil {
			return nil, 0, hErr
		}
		if !ok {
			continue
		}
		matches = append(matches, logCandidateMatch{
			candName:     candName,
			resolvedName: res.Name,
			currentID:    res.ID,
			logName:      logName,
		})
	}
	return matches, refusedCats, nil
}

func (ec *evalContext) evalSelector(ctx context.Context, n *singleNode) (ObjectResult, error) {
	var (
		targetRef    reference.Name
		hasTargetRef bool
	)

	// Step 1: Optional tracking selector (`@{u}` / `@{upstream}` / `@{push}`).
	if n.tracking != TrackingNone {
		var branchName string
		var err error
		switch n.selBase.kind {
		case baseImplicitHEAD, baseExplicitAt:
			branchName, err = resolveCurrentBranchShortName(ctx, ec.refs, ec.exprStr, n.operand)
			if err != nil {
				return ObjectResult{}, err
			}
		case baseDirectRef:
			raw := n.selBase.refName.String()
			if raw == "HEAD" {
				branchName, err = resolveCurrentBranchShortName(ctx, ec.refs, ec.exprStr, n.operand)
				if err != nil {
					return ObjectResult{}, err
				}
			} else {
				branchName = raw
			}
		case baseRefSpelling:
			if n.selBase.spelling == "HEAD" {
				branchName, err = resolveCurrentBranchShortName(ctx, ec.refs, ec.exprStr, n.operand)
				if err != nil {
					return ObjectResult{}, err
				}
			} else {
				branchName = n.selBase.spelling
			}
		case basePriorCheckout:
			src, pErr := extractPriorCheckoutTarget(ctx, ec.opts.History, n.selBase.priorN, ec.exprStr, n.operand)
			if pErr != nil {
				return ObjectResult{}, pErr
			}
			if src == "HEAD" {
				branchName, err = resolveCurrentBranchShortName(ctx, ec.refs, ec.exprStr, n.operand)
				if err != nil {
					return ObjectResult{}, err
				}
			} else {
				branchName = src
			}
		}

		bt, ok := ec.opts.Tracking.LookupBranchTracking(branchName)
		if !ok {
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       n.tracking.formLabel(),
				Reason:     "no tracking configuration for branch",
			}
		}
		if n.tracking == TrackingUpstream {
			targetRef = bt.Upstream
		} else {
			targetRef = bt.Push
		}
		if targetRef.IsZero() {
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       n.tracking.formLabel(),
				Reason:     "tracking target reference not configured",
			}
		}
		hasTargetRef = true

		if n.histMode == historyNone {
			return resolveDirectRef(ctx, ec.refs, targetRef, ec.exprStr, n.operand)
		}
	}

	// Step 2: Reference history ordinal or instant selector (`@{n}` / `@{<date>}`).
	var (
		matchedRef  reference.Name
		resolvedRef reference.Name
		currentID   object.ID
		logName     reference.Name
		alts        []Alternative
	)

	switch {
	case hasTargetRef:
		res, err := resolveDirectRef(ctx, ec.refs, targetRef, ec.exprStr, n.operand)
		if err != nil {
			return ObjectResult{}, err
		}
		ln, ok, hErr := checkCandidateHistory(ctx, ec.opts.History, targetRef, res.ResolvedReference)
		if hErr != nil {
			return ObjectResult{}, hErr
		}
		if !ok {
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       "@{...}",
				Reason:     "tracking reference has no history",
			}
		}
		matchedRef = targetRef
		resolvedRef = res.ResolvedReference
		currentID = res.ID
		logName = ln

	case n.selBase.kind == baseImplicitHEAD:
		// Nameless `@{n}` / `@{<date>}` uses current branch's history when HEAD is
		// symbolic and HEAD's history when detached.
		headName := reference.MustNewName("HEAD")
		res, err := resolveDirectRef(ctx, ec.refs, headName, ec.exprStr, n.operand)
		if err != nil {
			return ObjectResult{}, err
		}
		matchedRef = headName
		resolvedRef = res.ResolvedReference
		currentID = res.ID
		logName = res.ResolvedReference

	case n.selBase.kind == baseExplicitAt:
		// `@@{n}` substitutes `@` -> `HEAD` and performs named history lookup on `HEAD`.
		allowedAt := ec.opts.AllowedForms & (revision.FormSpecialName | revision.FormReferenceName)
		matches, refused, err := dwimLogSixRule(ctx, ec.refs, ec.opts.History, "HEAD", allowedAt)
		if err != nil {
			return ObjectResult{}, err
		}
		if len(matches) == 0 {
			if refused != 0 {
				return ObjectResult{}, &revision.FormRefusedError{
					Expression: ec.exprStr,
					Operand:    n.operand,
					Form:       "@",
					Categories: refused,
				}
			}
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       "@{...}",
				Reason:     "HEAD has no history",
			}
		}
		w := matches[0]
		matchedRef = w.candName
		resolvedRef = w.resolvedName
		currentID = w.currentID
		logName = w.logName
		for _, m := range matches[1:] {
			alts = append(alts, Alternative{
				Reference:         m.candName,
				ResolvedReference: m.resolvedName,
				ID:                m.currentID,
			})
		}

	case n.selBase.kind == baseDirectRef:
		res, err := resolveDirectRef(ctx, ec.refs, n.selBase.refName, ec.exprStr, n.operand)
		if err != nil {
			return ObjectResult{}, err
		}
		ln, ok, hErr := checkCandidateHistory(ctx, ec.opts.History, n.selBase.refName, res.ResolvedReference)
		if hErr != nil {
			return ObjectResult{}, hErr
		}
		if !ok {
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       "@{...}",
				Reason:     "reference has no history",
			}
		}
		matchedRef = n.selBase.refName
		resolvedRef = res.ResolvedReference
		currentID = res.ID
		logName = ln

	case n.selBase.kind == baseRefSpelling:
		matches, refused, err := dwimLogSixRule(ctx, ec.refs, ec.opts.History, n.selBase.spelling, ec.opts.AllowedForms)
		if err != nil {
			return ObjectResult{}, err
		}
		if len(matches) == 0 {
			if refused != 0 {
				return ObjectResult{}, &revision.FormRefusedError{
					Expression: ec.exprStr,
					Operand:    n.operand,
					Form:       n.selBase.spelling,
					Categories: refused,
				}
			}
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       "@{...}",
				Reason:     "no matching reference with history",
			}
		}
		w := matches[0]
		matchedRef = w.candName
		resolvedRef = w.resolvedName
		currentID = w.currentID
		logName = w.logName
		for _, m := range matches[1:] {
			alts = append(alts, Alternative{
				Reference:         m.candName,
				ResolvedReference: m.resolvedName,
				ID:                m.currentID,
			})
		}

	case n.selBase.kind == basePriorCheckout:
		src, err := extractPriorCheckoutTarget(ctx, ec.opts.History, n.selBase.priorN, ec.exprStr, n.operand)
		if err != nil {
			return ObjectResult{}, err
		}
		allowedPrior := ec.opts.AllowedForms & (revision.FormSpecialName | revision.FormReferenceName)
		matches, refused, err := dwimLogSixRule(ctx, ec.refs, ec.opts.History, src, allowedPrior)
		if err != nil {
			return ObjectResult{}, err
		}
		if len(matches) == 0 {
			if refused != 0 {
				return ObjectResult{}, &revision.FormRefusedError{
					Expression: ec.exprStr,
					Operand:    n.operand,
					Form:       src,
					Categories: refused,
				}
			}
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       "@{...}",
				Reason:     "prior checkout reference has no history",
			}
		}
		w := matches[0]
		matchedRef = w.candName
		resolvedRef = w.resolvedName
		currentID = w.currentID
		logName = w.logName
		for _, m := range matches[1:] {
			alts = append(alts, Alternative{
				Reference:         m.candName,
				ResolvedReference: m.resolvedName,
				ID:                m.currentID,
			})
		}
	}

	entries, err := ec.opts.History.History(ctx, logName)
	if err != nil && !errors.Is(err, reference.ErrNotExist) {
		return ObjectResult{}, err
	}

	switch n.histMode {
	case historyOrdinal:
		selectedID, ok := selectHistoryOrdinal(entries, currentID, n.histOrdinal)
		if !ok {
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       "@{n}",
				Reason:     "history ordinal out of range or absent",
			}
		}
		return ObjectResult{
			ID:                selectedID,
			MatchedReference:  matchedRef,
			ResolvedReference: resolvedRef,
			Alternatives:      alts,
		}, nil

	case historyInstant, historyDateText:
		atTime := n.histInstant
		if n.histMode == historyDateText {
			atTime = ec.resolvedDates[n]
		}
		selectedID, trunc, ok := selectHistoryInstant(entries, currentID, atTime)
		if !ok {
			return ObjectResult{}, &revision.UnknownRevisionError{
				Expression: ec.exprStr,
				Operand:    n.operand,
				Form:       "@{<date>}",
				Reason:     "history is empty or selected entry is absent",
			}
		}
		return ObjectResult{
			ID:                selectedID,
			MatchedReference:  matchedRef,
			ResolvedReference: resolvedRef,
			Alternatives:      alts,
			HistoryTruncation: trunc,
		}, nil

	default:
		return ObjectResult{}, &revision.InvalidExpressionError{
			Expression: ec.exprStr,
			Operand:    n.operand,
			Reason:     "missing selector action",
		}
	}
}

func selectHistoryOrdinal(entries []reflog.Entry, currentID object.ID, ordinal int) (object.ID, bool) {
	if ordinal < 0 {
		return object.ID{}, false
	}
	if len(entries) == 0 {
		if ordinal == 0 && currentID.IsSet() && !currentID.IsNull() {
			return currentID, true
		}
		return object.ID{}, false
	}
	if ordinal < len(entries) {
		id := entries[ordinal].NewID
		if !id.IsSet() || id.IsNull() {
			return object.ID{}, false
		}
		return id, true
	}
	if ordinal == len(entries) {
		id := entries[len(entries)-1].OldID
		if !id.IsSet() || id.IsNull() {
			return object.ID{}, false
		}
		return id, true
	}
	return object.ID{}, false
}

func selectHistoryInstant(
	entries []reflog.Entry,
	currentID object.ID,
	atTime int64,
) (object.ID, HistoryTruncation, bool) {
	if len(entries) == 0 {
		return object.ID{}, HistoryTruncation{}, false
	}
	for i, e := range entries {
		ts := e.Committer.When.Seconds
		if ts <= atTime {
			selected := currentID
			hasPrevOld := i > 0 && entries[i-1].OldID.IsSet() && !entries[i-1].OldID.IsNull()
			if hasPrevOld || ts == atTime {
				selected = e.NewID
			}
			if !selected.IsSet() || selected.IsNull() {
				return object.ID{}, HistoryTruncation{}, false
			}
			return selected, HistoryTruncation{}, true
		}
	}

	oldest := entries[len(entries)-1]
	selected := oldest.OldID
	if !selected.IsSet() || selected.IsNull() {
		selected = oldest.NewID
	}
	if !selected.IsSet() || selected.IsNull() {
		return object.ID{}, HistoryTruncation{}, false
	}
	return selected, HistoryTruncation{
		Truncated:         true,
		EarliestTimestamp: oldest.Committer.When.Seconds,
		EarliestTZMinutes: int(oldest.Committer.When.OffsetMinutes),
	}, true
}

func (ec *evalContext) resolveSelectorTrackingTarget(ctx context.Context, n *singleNode) (reference.Name, error) {
	var branchName string
	var err error
	switch n.selBase.kind {
	case baseImplicitHEAD, baseExplicitAt:
		branchName, err = resolveCurrentBranchShortName(ctx, ec.refs, ec.exprStr, n.operand)
		if err != nil {
			return reference.Name{}, err
		}
	case baseDirectRef:
		raw := n.selBase.refName.String()
		if raw == "HEAD" {
			branchName, err = resolveCurrentBranchShortName(ctx, ec.refs, ec.exprStr, n.operand)
			if err != nil {
				return reference.Name{}, err
			}
		} else {
			branchName = raw
		}
	case baseRefSpelling:
		if n.selBase.spelling == "HEAD" {
			branchName, err = resolveCurrentBranchShortName(ctx, ec.refs, ec.exprStr, n.operand)
			if err != nil {
				return reference.Name{}, err
			}
		} else {
			branchName = n.selBase.spelling
		}
	case basePriorCheckout:
		src, pErr := extractPriorCheckoutTarget(ctx, ec.opts.History, n.selBase.priorN, ec.exprStr, n.operand)
		if pErr != nil {
			return reference.Name{}, pErr
		}
		if src == "HEAD" {
			branchName, err = resolveCurrentBranchShortName(ctx, ec.refs, ec.exprStr, n.operand)
			if err != nil {
				return reference.Name{}, err
			}
		} else {
			branchName = src
		}
	}

	bt, ok := ec.opts.Tracking.LookupBranchTracking(branchName)
	if !ok {
		return reference.Name{}, &revision.UnknownRevisionError{
			Expression: ec.exprStr,
			Operand:    n.operand,
			Form:       n.tracking.formLabel(),
			Reason:     "no tracking configuration for branch",
		}
	}
	var targetRef reference.Name
	if n.tracking == TrackingUpstream {
		targetRef = bt.Upstream
	} else {
		targetRef = bt.Push
	}
	if targetRef.IsZero() {
		return reference.Name{}, &revision.UnknownRevisionError{
			Expression: ec.exprStr,
			Operand:    n.operand,
			Form:       n.tracking.formLabel(),
			Reason:     "tracking target reference not configured",
		}
	}
	return targetRef, nil
}

// ResolveReflogStart resolves a positive single-object revision [Expression]
// into a [revision.ReflogStart]:
//   - Nameless `@{...}` resolves to the branch `HEAD` symbolically names
//     (failing when `HEAD` is detached or unborn).
//   - `@{-n}`, `@{upstream}`, and `@{push}` expand their checkout/tracking
//     reference before history lookup.
//   - History candidates are probed in order: `<name>`, the reference `<name>`
//     resolves to, `refs/<name>`, `refs/heads/<name>`, and unambiguous six-rule
//     history guessing, taking the first candidate with at least one readable
//     entry.
//   - Operands without readable reference history or with selectors past the
//     available entries return `(revision.ReflogStart{}, false, nil)`.
func ResolveReflogStart(
	ctx context.Context,
	refs reference.Reader,
	expr Expression,
	opts ResolveOptions,
) (revision.ReflogStart, bool, error) {
	assertContext(ctx)
	exprStr := expr.exprLabel()
	if expr.IsZero() || expr.IsRange() {
		return revision.ReflogStart{}, false, &revision.InvalidExpressionError{
			Expression: exprStr,
			Reason:     "reflog start requires a single positive revision expression",
		}
	}
	if !opts.AllowedForms.Valid() {
		return revision.ReflogStart{}, false, &revision.InvalidExpressionError{
			Expression: exprStr,
			Reason:     "invalid allowed form category mask",
		}
	}
	if err := expr.CheckAllowed(opts.AllowedForms); err != nil {
		return revision.ReflogStart{}, false, err
	}
	if !opts.Disambiguate.Valid() {
		return revision.ReflogStart{}, false, &revision.InvalidExpressionError{
			Expression: exprStr,
			Reason:     "invalid disambiguation hint",
		}
	}
	if opts.History == nil {
		return revision.ReflogStart{}, false, &revision.MissingDependencyError{
			Expression: exprStr,
			Dependency: "History",
		}
	}

	n := expr.single
	if n.kind == singleSelector {
		if n.tracking != TrackingNone && !hasTrackingSource(opts.Tracking) {
			return revision.ReflogStart{}, false, &revision.MissingDependencyError{
				Expression: exprStr,
				Operand:    n.operand,
				Form:       n.tracking.formLabel(),
				Dependency: "Tracking",
			}
		}
		if (n.tracking != TrackingNone || n.selBase.kind == baseImplicitHEAD) && refs == nil {
			return revision.ReflogStart{}, false, &revision.MissingDependencyError{
				Expression: exprStr,
				Operand:    n.operand,
				Dependency: "References",
			}
		}
		if n.histMode == historyDateText && !hasDateParser(opts.DateParser) {
			return revision.ReflogStart{}, false, &revision.MissingDependencyError{
				Expression: exprStr,
				Operand:    n.histDateRaw,
				Form:       "@{<date>}",
				Dependency: "DateParser",
			}
		}
	}
	if refs != nil {
		if f, ok := reference.UnwrapAs[reference.Formatter](refs); ok {
			depFmt := f.Format()
			if depFmt != object.FormatUnset {
				if !depFmt.Valid() {
					return revision.ReflogStart{}, false, &object.InvalidIDError{Format: depFmt}
				}
				if expr.format.Valid() && depFmt != expr.format {
					return revision.ReflogStart{}, false, &object.FormatMismatchError{Expected: expr.format, Actual: depFmt}
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return revision.ReflogStart{}, false, err
	}

	var parsedDateSec int64
	if n.kind == singleSelector && n.histMode == historyDateText {
		ts, dErr := opts.DateParser.ParseDate(n.histDateRaw)
		if dErr != nil {
			return revision.ReflogStart{}, false, &revision.InvalidExpressionError{
				Expression: exprStr,
				Operand:    n.histDateRaw,
				Form:       "@{<date>}",
				Reason:     dErr.Error(),
			}
		}
		parsedDateSec = ts
	}

	opCtx := ctx
	if !opts.AllowPromisorFetch {
		opCtx = promisor.WithoutFetch(ctx)
	}
	ec := &evalContext{
		refs:    refs,
		opts:    opts,
		format:  expr.format,
		exprStr: exprStr,
	}

	selKind := revision.ReflogSelectNone
	selIdx := 0
	var selTime object.RecordedTime
	var branch string

	switch n.kind {
	case singleSelector:
		switch n.histMode {
		case historyNone:
			selKind = revision.ReflogSelectNone
		case historyOrdinal:
			selKind = revision.ReflogSelectIndex
			selIdx = n.histOrdinal
		case historyInstant:
			selKind = revision.ReflogSelectDate
			selTime = object.RecordedTime{Seconds: n.histInstant}
		case historyDateText:
			selKind = revision.ReflogSelectDate
			selTime = object.RecordedTime{Seconds: parsedDateSec}
		}
		if n.tracking != TrackingNone {
			targetRef, tErr := ec.resolveSelectorTrackingTarget(opCtx, n)
			if tErr != nil {
				return revision.ReflogStart{}, false, tErr
			}
			branch = targetRef.String()
		} else {
			switch n.selBase.kind {
			case baseImplicitHEAD:
				shortBranch, bErr := resolveCurrentBranchShortName(opCtx, ec.refs, ec.exprStr, n.operand)
				if bErr != nil {
					return revision.ReflogStart{}, false, bErr
				}
				branch = "refs/heads/" + shortBranch
			case baseExplicitAt:
				branch = "HEAD"
			case baseDirectRef:
				branch = n.selBase.refName.String()
			case baseRefSpelling:
				branch = n.selBase.spelling
			case basePriorCheckout:
				src, pErr := extractPriorCheckoutTarget(opCtx, ec.opts.History, n.selBase.priorN, ec.exprStr, n.operand)
				if pErr != nil {
					return revision.ReflogStart{}, false, pErr
				}
				branch = src
			}
		}

	case singlePriorCheckout:
		src, pErr := extractPriorCheckoutTarget(opCtx, ec.opts.History, n.priorN, ec.exprStr, n.operand)
		if pErr != nil {
			return revision.ReflogStart{}, false, pErr
		}
		branch = src

	case singleImplicitHEAD, singleAt:
		branch = "HEAD"

	case singleDirectRef:
		branch = n.refName.String()

	case singleAmbiguous:
		branch = n.spelling

	case singleOperationName:
		branch = n.operand

	default:
		return revision.ReflogStart{}, false, nil
	}

	if branch == "" {
		return revision.ReflogStart{}, false, nil
	}

	tryHistory := func(candStr string) (reference.Name, []reflog.Entry, bool, error) {
		nm, nErr := reference.NewName(candStr)
		if nErr != nil {
			return reference.Name{}, nil, false, nil
		}
		ents, hErr := ec.opts.History.History(opCtx, nm)
		if hErr != nil {
			if errors.Is(hErr, reference.ErrInvalidName) || errors.Is(hErr, reference.ErrNotExist) {
				return reference.Name{}, nil, false, nil
			}
			return reference.Name{}, nil, false, hErr
		}
		if len(ents) > 0 {
			return nm, ents, true, nil
		}
		return reference.Name{}, nil, false, nil
	}

	var (
		winner  reference.Name
		entries []reflog.Entry
		found   bool
		err     error
	)

	// 1. `<branch>` itself.
	winner, entries, found, err = tryHistory(branch)
	if err != nil {
		return revision.ReflogStart{}, false, err
	}

	// 2. Reference `<branch>` resolves to.
	if !found && ec.refs != nil {
		if nm, nErr := reference.NewName(branch); nErr == nil {
			res, rErr := reference.Resolve(opCtx, ec.refs, nm)
			if rErr != nil {
				if !errors.Is(rErr, reference.ErrNotExist) && !errors.Is(rErr, reference.ErrUnresolvable) && !errors.Is(rErr, reference.ErrInvalidName) {
					return revision.ReflogStart{}, false, rErr
				}
			} else if !res.Name.IsZero() && res.Name != nm {
				winner, entries, found, err = tryHistory(res.Name.String())
				if err != nil {
					return revision.ReflogStart{}, false, err
				}
			}
		}
	}

	// 3. `refs/<branch>`.
	if !found {
		winner, entries, found, err = tryHistory("refs/" + branch)
		if err != nil {
			return revision.ReflogStart{}, false, err
		}
	}

	// 4. `refs/heads/<branch>`.
	if !found {
		winner, entries, found, err = tryHistory("refs/heads/" + branch)
		if err != nil {
			return revision.ReflogStart{}, false, err
		}
	}

	// 5. Unambiguous six-rule history guessing.
	if !found && ec.refs != nil {
		allowed := ec.opts.AllowedForms & (revision.FormSpecialName | revision.FormReferenceName)
		matches, _, dErr := dwimLogSixRule(opCtx, ec.refs, ec.opts.History, branch, allowed)
		if dErr != nil {
			return revision.ReflogStart{}, false, dErr
		}
		if len(matches) == 1 {
			winner, entries, found, err = tryHistory(matches[0].logName.String())
			if err != nil {
				return revision.ReflogStart{}, false, err
			}
		}
	}

	if !found || len(entries) == 0 {
		return revision.ReflogStart{}, false, nil
	}

	switch selKind {
	case revision.ReflogSelectIndex:
		if selIdx >= len(entries) {
			return revision.ReflogStart{}, false, nil
		}
	case revision.ReflogSelectDate:
		if !slices.ContainsFunc(entries, func(e reflog.Entry) bool { return e.Committer.When.Seconds <= selTime.Seconds }) {
			return revision.ReflogStart{}, false, nil
		}
	}

	return revision.ReflogStart{
		Name:     winner,
		Selector: selKind,
		Index:    selIdx,
		Time:     selTime,
	}, true, nil
}
