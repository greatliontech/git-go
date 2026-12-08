package fsck

import (
	"context"
	"reflect"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reftable"
)

const (
	maxVerifyPartitionDepth  = 6
	maxVerifyPartitionBudget = 128
)

func containsSeenPhys(seenPhys []any, inspector any) bool {
	for _, prev := range seenPhys {
		if sameComparableInterface(prev, inspector) {
			return true
		}
	}
	return false
}

func markSeenPhys(seenPhys *[]any, inspector any) bool {
	if seenPhys == nil || inspector == nil {
		return false
	}
	if containsSeenPhys(*seenPhys, inspector) {
		return true
	}
	if reflect.ValueOf(inspector).Comparable() {
		*seenPhys = append(*seenPhys, inspector)
	}
	return false
}

func isAncestorStore(ancestors []reference.Source, candidate reference.Source) bool {
	if candidate == nil {
		return false
	}
	return slices.ContainsFunc(ancestors, func(anc reference.Source) bool {
		return sameComparableInterface(anc, candidate)
	})
}

func samePartitionTarget(a, b reference.Source) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return sameComparableInterface(a, b) || reference.SameUnderlyingStore(a, b)
}

// VerifyRefs inspects s's reference representation under policy and opts.
// Policy options are validated before initial cancellation, and initial
// cancellation is checked before reading storage.
func VerifyRefs(ctx context.Context, s reference.Source, policy check.Policy, opts RefVerifyOptions) (RefVerifyReport, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in VerifyRefs is misuse")
	}
	if s == nil {
		panic("fsck: nil Source in VerifyRefs is misuse")
	}
	resolved, err := ResolveRefPolicy(policy)
	if err != nil {
		return RefVerifyReport{}, err
	}
	return VerifyRefsResolved(ctx, s, resolved, opts)
}

// VerifyRefsResolved inspects s's reference representation using a pre-resolved
// [check.ResolvedPolicy] and opts.
func VerifyRefsResolved(ctx context.Context, s reference.Source, resolved check.ResolvedPolicy, opts RefVerifyOptions) (RefVerifyReport, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in VerifyRefsResolved is misuse")
	}
	if s == nil {
		panic("fsck: nil Source in VerifyRefsResolved is misuse")
	}
	budget := maxVerifyPartitionBudget
	var seenPhys []any
	return verifyResolvedDepth(ctx, s, resolved, opts, 0, nil, &budget, &seenPhys)
}

func verifyResolvedDepth(
	ctx context.Context,
	s reference.Source,
	resolved check.ResolvedPolicy,
	opts RefVerifyOptions,
	depth int,
	ancestors []reference.Source,
	budget *int,
	seenPhys *[]any,
) (RefVerifyReport, error) {
	if depth <= maxVerifyPartitionDepth && *budget > 0 {
		if pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](s); ok {
			*budget--
			nextAncestors := append(ancestors[:len(ancestors):len(ancestors)], s)
			spec := pvp.PhysicalViewSpec()
			privIsAnc := isAncestorStore(nextAncestors, spec.Private)
			sharedIsAnc := isAncestorStore(nextAncestors, spec.Shared)
			if spec.Private == nil {
				if spec.Shared == nil {
					if err := checkContext(ctx); err != nil {
						return RefVerifyReport{Unexamined: []string{"<store>"}}, err
					}
					return RefVerifyReport{}, nil
				}
				if !sharedIsAnc && hasPhysicalCapability(spec.Shared, depth+1, nextAncestors, *seenPhys) {
					return verifyResolvedDepth(ctx, spec.Shared, resolved, opts, depth+1, nextAncestors, budget, seenPhys)
				}
				return verifyDirectLeafView(ctx, s, resolved, opts, "", nil, nil, seenPhys)
			}
			if privIsAnc && (spec.Shared == nil || sharedIsAnc) {
				return verifyDirectLeafView(ctx, s, resolved, opts, "", nil, nil, seenPhys)
			}
			hasPhysShared := spec.Shared != nil && !sharedIsAnc && hasPhysicalCapability(spec.Shared, depth+1, nextAncestors, *seenPhys)
			hasPhysPriv := !privIsAnc && hasPhysicalCapability(spec.Private, depth+1, nextAncestors, *seenPhys)
			if hasPhysShared || hasPhysPriv || spec.QualifyPrivate != nil || spec.Shared == nil {
				if !privIsAnc && !sharedIsAnc && spec.QualifyPrivate == nil && spec.Shared != nil && samePartitionTarget(spec.Private, spec.Shared) {
					if hasPhysShared {
						return verifyResolvedDepth(ctx, spec.Shared, resolved, opts, depth+1, nextAncestors, budget, seenPhys)
					}
					return verifyResolvedDepth(ctx, spec.Private, resolved, opts, depth+1, nextAncestors, budget, seenPhys)
				}
				var privRep RefVerifyReport
				var privErr error
				if privIsAnc {
					privRep, privErr = verifyDirectLeafView(ctx, spec.Private, resolved, opts, spec.PrivateStackLabel, spec.QualifyPrivate, spec.IsPrivateRaw, seenPhys)
				} else {
					privRep, privErr = verifyQualifiedView(ctx, spec.Private, resolved, opts, spec.PrivateStackLabel, spec.QualifyPrivate, spec.IsPrivateRaw, depth+1, nextAncestors, budget, seenPhys)
				}
				if privErr != nil {
					if spec.SharedUnexamined != "" {
						privRep.Unexamined = append(privRep.Unexamined, spec.SharedUnexamined)
					}
					return privRep, privErr
				}
				if spec.Shared == nil {
					return privRep, nil
				}
				// Re-evaluate hasPhysShared after verifying Private so an already-inspected
				// physical brick reachable through a cyclic Shared wrapper is not re-expanded.
				hasPhysShared = !sharedIsAnc && hasPhysicalCapability(spec.Shared, depth+1, nextAncestors, *seenPhys)
				var sharedRep RefVerifyReport
				var sharedErr error
				if sharedIsAnc {
					var sharedFilter func(string) bool
					if spec.IsPrivateRaw != nil {
						sharedFilter = func(raw string) bool {
							return !spec.IsPrivateRaw(raw)
						}
					}
					sharedRep, sharedErr = verifyDirectLeafView(ctx, spec.Shared, resolved, opts, "", nil, sharedFilter, seenPhys)
				} else if hasPhysShared {
					sharedRep, sharedErr = verifyResolvedDepth(ctx, spec.Shared, resolved, opts, depth+1, nextAncestors, budget, seenPhys)
				} else if spec.IsPrivateRaw == nil {
					sharedRep, sharedErr = verifyDirectLeafView(ctx, spec.Shared, resolved, opts, "", nil, nil, seenPhys)
				} else if err := checkContext(ctx); err != nil {
					sharedRep, sharedErr = RefVerifyReport{Unexamined: []string{"<store>"}}, err
				} else {
					sharedRep, sharedErr = verifyStoreValuesFiltered(ctx, reference.RawSource(spec.Shared), resolved, opts, nil, func(raw string) bool {
						return !spec.IsPrivateRaw(raw)
					})
				}
				return MergeRefReports(privRep, sharedRep), sharedErr
			}
			return verifyDirectLeafView(ctx, s, resolved, opts, "", nil, nil, seenPhys)
		}
	}

	if fi, ok := reference.UnwrapAs[files.PhysicalInspector](s); ok {
		if markSeenPhys(seenPhys, fi) {
			return RefVerifyReport{}, nil
		}
		return verifyPhysicalFiles(ctx, fi, resolved, opts, nil)
	}

	if ri, ok := reference.UnwrapAs[reftable.PhysicalStackInspector](s); ok {
		if markSeenPhys(seenPhys, ri) {
			return RefVerifyReport{}, nil
		}
		return verifyPhysicalReftable(ctx, ri, resolved, opts, "", nil)
	}

	if depth <= maxVerifyPartitionDepth && *budget > 0 {
		if pp, ok := reference.UnwrapAs[partition.Provider](s); ok {
			*budget--
			nextAncestors := append(ancestors[:len(ancestors):len(ancestors)], s)
			priv, shared := pp.Partitions()
			privIsAnc := isAncestorStore(nextAncestors, priv)
			sharedIsAnc := isAncestorStore(nextAncestors, shared)
			hasPhysShared := shared != nil && !sharedIsAnc && hasPhysicalCapability(shared, depth+1, nextAncestors, *seenPhys)
			hasPhysPriv := priv != nil && !privIsAnc && hasPhysicalCapability(priv, depth+1, nextAncestors, *seenPhys)
			if hasPhysShared || hasPhysPriv {
				if err := checkContext(ctx); err != nil {
					return RefVerifyReport{Unexamined: []string{"<store>"}}, err
				}
				if priv == nil || (!privIsAnc && !sharedIsAnc && shared != nil && samePartitionTarget(priv, shared)) {
					if hasPhysShared {
						return verifyResolvedDepth(ctx, shared, resolved, opts, depth+1, nextAncestors, budget, seenPhys)
					}
					if hasPhysPriv {
						return verifyResolvedDepth(ctx, priv, resolved, opts, depth+1, nextAncestors, budget, seenPhys)
					}
					return verifyDirectLeafView(ctx, s, resolved, opts, "", nil, nil, seenPhys)
				}
				var privRep RefVerifyReport
				var privErr error
				if privIsAnc || !hasPhysPriv {
					privRep, privErr = verifyDirectLeafView(ctx, priv, resolved, opts, "", nil, nil, seenPhys)
				} else {
					privRep, privErr = verifyResolvedDepth(ctx, priv, resolved, opts, depth+1, nextAncestors, budget, seenPhys)
				}
				if privErr != nil {
					privRep.Unexamined = append(privRep.Unexamined, "<shared>")
					return privRep, privErr
				}
				if shared == nil {
					return privRep, nil
				}
				hasPhysShared = !sharedIsAnc && hasPhysicalCapability(shared, depth+1, nextAncestors, *seenPhys)
				var sharedRep RefVerifyReport
				var sharedErr error
				if sharedIsAnc || !hasPhysShared {
					sharedRep, sharedErr = verifyDirectLeafView(ctx, shared, resolved, opts, "", nil, nil, seenPhys)
				} else {
					sharedRep, sharedErr = verifyResolvedDepth(ctx, shared, resolved, opts, depth+1, nextAncestors, budget, seenPhys)
				}
				return MergeRefReports(privRep, sharedRep), sharedErr
			}
		}
	}

	return verifyDirectLeafView(ctx, s, resolved, opts, "", nil, nil, seenPhys)
}

func hasPhysicalCapability(st reference.Source, depth int, ancestors []reference.Source, seenPhys []any) bool {
	probeBudget := maxVerifyPartitionBudget
	return hasPhysicalCapabilityDepth(st, depth, ancestors, &probeBudget, seenPhys)
}

func hasPhysicalCapabilityDepth(st reference.Source, depth int, ancestors []reference.Source, budget *int, seenPhys []any) bool {
	if st == nil || depth > maxVerifyPartitionDepth || isAncestorStore(ancestors, st) {
		return false
	}
	if fi, ok := reference.UnwrapAs[files.PhysicalInspector](st); ok {
		return !containsSeenPhys(seenPhys, fi)
	}
	if ri, ok := reference.UnwrapAs[reftable.PhysicalStackInspector](st); ok {
		return !containsSeenPhys(seenPhys, ri)
	}
	if *budget <= 0 {
		return false
	}
	nextAncestors := append(ancestors[:len(ancestors):len(ancestors)], st)
	if pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](st); ok {
		*budget--
		spec := pvp.PhysicalViewSpec()
		if spec.Private != nil && !isAncestorStore(nextAncestors, spec.Private) && spec.QualifyPrivate != nil {
			return true
		}
		return (spec.Shared != nil && !isAncestorStore(nextAncestors, spec.Shared) && hasPhysicalCapabilityDepth(spec.Shared, depth+1, nextAncestors, budget, seenPhys)) ||
			(spec.Private != nil && !isAncestorStore(nextAncestors, spec.Private) && hasPhysicalCapabilityDepth(spec.Private, depth+1, nextAncestors, budget, seenPhys))
	}
	if pp, ok := reference.UnwrapAs[partition.Provider](st); ok {
		*budget--
		priv, shared := pp.Partitions()
		return (shared != nil && !isAncestorStore(nextAncestors, shared) && hasPhysicalCapabilityDepth(shared, depth+1, nextAncestors, budget, seenPhys)) ||
			(priv != nil && !isAncestorStore(nextAncestors, priv) && hasPhysicalCapabilityDepth(priv, depth+1, nextAncestors, budget, seenPhys))
	}
	return false
}

func verifyDirectLeafView(
	ctx context.Context,
	st reference.Source,
	resolved check.ResolvedPolicy,
	opts RefVerifyOptions,
	stackLabel string,
	qualifyRef func(string) string,
	includeRaw func(string) bool,
	seenPhys *[]any,
) (RefVerifyReport, error) {
	if fi, ok := reference.UnwrapAs[files.PhysicalInspector](st); ok {
		if markSeenPhys(seenPhys, fi) {
			return RefVerifyReport{}, nil
		}
		return verifyPhysicalFiles(ctx, fi, resolved, opts, qualifyRef)
	}
	if ri, ok := reference.UnwrapAs[reftable.PhysicalStackInspector](st); ok {
		if markSeenPhys(seenPhys, ri) {
			return RefVerifyReport{}, nil
		}
		return verifyPhysicalReftable(ctx, ri, resolved, opts, stackLabel, qualifyRef)
	}
	if err := checkContext(ctx); err != nil {
		unex := "<store>"
		if qualifyRef != nil {
			unex = qualifyRef(unex)
		}
		return RefVerifyReport{Unexamined: []string{unex}}, err
	}
	return verifyStoreValuesFiltered(ctx, reference.RawSource(st), resolved, opts, qualifyRef, includeRaw)
}

func verifyQualifiedView(
	ctx context.Context,
	st reference.Source,
	resolved check.ResolvedPolicy,
	opts RefVerifyOptions,
	stackLabel string,
	qualifyRef func(string) string,
	includeRaw func(string) bool,
	depth int,
	ancestors []reference.Source,
	budget *int,
	seenPhys *[]any,
) (RefVerifyReport, error) {
	if fi, ok := reference.UnwrapAs[files.PhysicalInspector](st); ok {
		if markSeenPhys(seenPhys, fi) {
			return RefVerifyReport{}, nil
		}
		return verifyPhysicalFiles(ctx, fi, resolved, opts, qualifyRef)
	}
	if ri, ok := reference.UnwrapAs[reftable.PhysicalStackInspector](st); ok {
		if markSeenPhys(seenPhys, ri) {
			return RefVerifyReport{}, nil
		}
		return verifyPhysicalReftable(ctx, ri, resolved, opts, stackLabel, qualifyRef)
	}
	if qualifyRef == nil && !isAncestorStore(ancestors, st) && hasPhysicalCapability(st, depth, ancestors, *seenPhys) {
		return verifyResolvedDepth(ctx, st, resolved, opts, depth, ancestors, budget, seenPhys)
	}
	return verifyDirectLeafView(ctx, st, resolved, opts, stackLabel, qualifyRef, includeRaw, seenPhys)
}

// VerifyRefStoreValues runs generic value-level verification over s.Each under
// resolved and opts.
func VerifyRefStoreValues(ctx context.Context, s reference.Source, resolved check.ResolvedPolicy, opts RefVerifyOptions) (RefVerifyReport, error) {
	return verifyStoreValuesFiltered(ctx, s, resolved, opts, nil, nil)
}

func verifyStoreValuesFiltered(
	ctx context.Context,
	s reference.Source,
	resolved check.ResolvedPolicy,
	opts RefVerifyOptions,
	qualifyRef func(string) string,
	includeRaw func(string) bool,
) (RefVerifyReport, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in VerifyRefStoreValues is misuse")
	}
	if s == nil {
		panic("fsck: nil Source in VerifyRefStoreValues is misuse")
	}
	qualify := func(raw string) string {
		if qualifyRef != nil {
			return qualifyRef(raw)
		}
		return raw
	}
	var report RefVerifyReport
	var cancelErr error
	err := s.Each(ctx, "", func(ref reference.Ref) error {
		if includeRaw != nil && !includeRaw(ref.Name) {
			return nil
		}
		qRef := ref
		if qualifyRef != nil {
			qRef.Name = qualify(ref.Name)
		}
		if cancelErr != nil {
			report.Unexamined = append(report.Unexamined, qRef.Name)
			return nil
		}
		if cErr := checkContext(ctx); cErr != nil {
			cancelErr = cErr
			report.Unexamined = append(report.Unexamined, qRef.Name)
			return nil
		}
		report.Examined = append(report.Examined, qRef.Name)
		report.Findings = append(report.Findings, VerifyRef(resolved, qRef, opts)...)
		return nil
	})
	if err != nil {
		report.Unexamined = append(report.Unexamined, "<remaining>")
	} else if cancelErr != nil {
		err = cancelErr
	}
	return report, err
}

// VerifyRef applies generic name, broken-payload, and target checks to a single
// enumerated [reference.Ref] entry under resolved and opts.
func VerifyRef(resolved check.ResolvedPolicy, ref reference.Ref, opts RefVerifyOptions) []RefFinding {
	var findings []RefFinding
	if opts.CheckNames {
		_, innerName, _ := refpolicy.StripWorktreeQualification(ref.Name)
		var nameOK bool
		if opts.VerifyRefName != nil {
			nameOK = opts.VerifyRefName(innerName, false)
		} else {
			nameOK = refpolicy.IsRootName(innerName) || refpolicy.IsValidNativeRefSyntax(innerName, false)
		}
		if !nameOK {
			EmitRefFinding(&findings, resolved, CheckBadRefName, ref.Name, ref.Name, 0, "invalid reference name syntax", []byte(innerName))
		}
	}
	if ref.Broken {
		EmitRefFinding(&findings, resolved, CheckBadRefContent, ref.Name, ref.Name, 0, ref.BrokenDetail, slices.Clone(ref.RawBytes))
		return findings
	}
	if ref.Value.IsDirect() {
		findings = append(findings, CheckRefTarget(resolved, ref.Name, false, ref.Value.TargetID(), "", ref.Name, opts)...)
	} else if ref.Value.IsSymbolic() {
		findings = append(findings, CheckRefTarget(resolved, ref.Name, true, object.ID{}, ref.Value.Target().String(), ref.Name, opts)...)
	}
	return findings
}

// CheckRefTarget applies common reference target checks to a parsed direct ID
// (which may be the all-zero null ID) or symbolic target string under opts.
func CheckRefTarget(
	resolved check.ResolvedPolicy,
	refName string,
	isSymbolic bool,
	directID object.ID,
	symTarget string,
	path string,
	opts RefVerifyOptions,
) []RefFinding {
	var findings []RefFinding
	if !isSymbolic {
		if directID.IsNull() {
			EmitRefFinding(&findings, resolved, CheckBadRefOid, refName, path, 0, "direct reference has null object ID", []byte(directID.String()))
		}
		return findings
	}

	if !opts.CheckTargets {
		if _, err := reference.NewName(symTarget); err != nil {
			EmitRefFinding(&findings, resolved, CheckBadReferentName, refName, path, 0, "symbolic referent fails structural framing", []byte(symTarget))
		}
		return findings
	}

	_, innerSource, _ := refpolicy.StripWorktreeQualification(refName)
	if innerSource == "HEAD" && !strings.HasPrefix(symTarget, "refs/heads/") {
		eff := EmitRefFinding(&findings, resolved, CheckBadHeadTarget, refName, path, 0, "HEAD symbolic target does not start with refs/heads/", []byte(symTarget))
		if eff == check.SeverityError || eff == check.SeverityFatal {
			return findings
		}
	}

	if refpolicy.IsRootName(symTarget) {
		return findings
	}

	if !refpolicy.IsValidNativeRefSyntax(symTarget, false) {
		eff := EmitRefFinding(&findings, resolved, CheckBadReferentName, refName, path, 0, "symbolic referent fails native reference syntax", []byte(symTarget))
		if eff == check.SeverityError || eff == check.SeverityFatal {
			return findings
		}
	}

	if !strings.HasPrefix(symTarget, "refs/") && !strings.HasPrefix(symTarget, "worktrees/") {
		EmitRefFinding(&findings, resolved, CheckSymrefTargetIsNotARef, refName, path, 0, "symbolic referent outside refs/ and worktrees/", []byte(symTarget))
	}
	return findings
}
