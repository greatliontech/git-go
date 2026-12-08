package merge

import (
	"context"
	"errors"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
)

// SubmoduleSource provides read-only object-graph and optional reference-scan
// capabilities for a single submodule path without accessing host submodule
// worktrees or network remotes.
type SubmoduleSource struct {
	Objects    object.Reader
	References reference.Scanner
}

// SubmoduleResolver supplies the [SubmoduleSource] for a submodule path when
// available.
type SubmoduleResolver interface {
	ResolveSubmodule(ctx context.Context, path string) (SubmoduleSource, bool, error)
}

// SubmoduleResolverFunc adapts an ordinary function to [SubmoduleResolver].
type SubmoduleResolverFunc func(ctx context.Context, path string) (SubmoduleSource, bool, error)

// ResolveSubmodule invokes f(ctx, path), or fails with [ErrInvalidMergeOptions]
// when f is nil.
func (f SubmoduleResolverFunc) ResolveSubmodule(ctx context.Context, path string) (SubmoduleSource, bool, error) {
	if ctx == nil {
		panic("merge: nil context.Context in SubmoduleResolverFunc.ResolveSubmodule is misuse")
	}
	if f == nil {
		return SubmoduleSource{}, false, &InvalidMergeOptionsError{
			Path:   path,
			Option: "Submodules",
			Reason: "nil SubmoduleResolverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return SubmoduleSource{}, false, err
	}
	return f(ctx, path)
}

type submoduleMergeOutcome struct {
	resultID   object.ID
	clean      bool
	notice     NoticeType
	candidates []object.ID
}

func isMissingSubmoduleObject(err error) bool {
	return errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised)
}

func peelSubmoduleCommit(ctx context.Context, r object.Reader, id object.ID) (object.Commit, bool, error) {
	curID := id
	const maxTagDepth = 64
	for depth := 0; depth < maxTagDepth; depth++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		obj, err := r.Object(ctx, curID)
		if err != nil {
			if isMissingSubmoduleObject(err) {
				return nil, false, nil
			}
			return nil, false, object.AttachSourceErrorID(curID, err)
		}
		switch obj.Kind() {
		case object.KindCommit:
			if c, ok := obj.(object.Commit); ok {
				return object.BindReader(c, r).(object.Commit), true, nil
			}
			lazy, lErr := object.NewLazyObject(obj.ID(), object.KindCommit, obj, r)
			if lErr != nil {
				return nil, false, lErr
			}
			return lazy.(object.Commit), true, nil
		case object.KindTag:
			var tagObj object.Tag
			if t, ok := obj.(object.Tag); ok {
				tagObj = t
			} else {
				lazy, lErr := object.NewLazyObject(obj.ID(), object.KindTag, obj, r)
				if lErr != nil {
					return nil, false, lErr
				}
				tagObj = lazy.(object.Tag)
			}
			target, tErr := tagObj.Target(ctx)
			if tErr != nil {
				if isMissingSubmoduleObject(tErr) {
					return nil, false, nil
				}
				return nil, false, object.AttachSourceErrorID(curID, tErr)
			}
			curID = target.ID()
		default:
			return nil, false, &object.UnexpectedObjectTypeError{
				ID:       curID,
				Expected: object.KindCommit,
				Actual:   obj.Kind(),
			}
		}
	}
	return nil, false, &object.MalformedObjectError{ID: id, Field: "tag"}
}

func mergeSubmoduleEntry(
	ctx context.Context,
	resolver SubmoduleResolver,
	path string,
	baseID object.ID,
	hasBase bool,
	oursID object.ID,
	theirsID object.ID,
	inner bool,
) (submoduleMergeOutcome, error) {
	fallback := oursID
	if inner {
		fallback = baseID
	}

	if resolver == nil {
		return submoduleMergeOutcome{
			resultID: fallback,
			clean:    false,
			notice:   NoticeConflictSubmoduleNotInitialized,
		}, nil
	}
	src, available, err := resolver.ResolveSubmodule(ctx, path)
	if err != nil {
		return submoduleMergeOutcome{}, err
	}
	if !available || src.Objects == nil {
		return submoduleMergeOutcome{
			resultID: fallback,
			clean:    false,
			notice:   NoticeConflictSubmoduleNotInitialized,
		}, nil
	}

	if !hasBase || baseID.IsAbsent() {
		return submoduleMergeOutcome{
			resultID: fallback,
			clean:    false,
			notice:   NoticeConflictSubmoduleLacksMergeBase,
		}, nil
	}

	commitO, okO, err := peelSubmoduleCommit(ctx, src.Objects, baseID)
	if err != nil {
		return submoduleMergeOutcome{notice: NoticeErrorSubmoduleCorrupt}, err
	}
	if !okO {
		return submoduleMergeOutcome{
			resultID: fallback,
			clean:    false,
			notice:   NoticeConflictSubmoduleNoHistory,
		}, nil
	}
	commitA, okA, err := peelSubmoduleCommit(ctx, src.Objects, oursID)
	if err != nil {
		return submoduleMergeOutcome{notice: NoticeErrorSubmoduleCorrupt}, err
	}
	if !okA {
		return submoduleMergeOutcome{
			resultID: fallback,
			clean:    false,
			notice:   NoticeConflictSubmoduleNoHistory,
		}, nil
	}
	commitB, okB, err := peelSubmoduleCommit(ctx, src.Objects, theirsID)
	if err != nil {
		return submoduleMergeOutcome{notice: NoticeErrorSubmoduleCorrupt}, err
	}
	if !okB {
		return submoduleMergeOutcome{
			resultID: fallback,
			clean:    false,
			notice:   NoticeConflictSubmoduleNoHistory,
		}, nil
	}

	ancOA, err := revision.IsAncestor(ctx, commitO, commitA)
	if err != nil {
		if isMissingSubmoduleObject(err) {
			return submoduleMergeOutcome{
				resultID: fallback,
				clean:    false,
				notice:   NoticeConflictSubmoduleNoHistory,
			}, nil
		}
		return submoduleMergeOutcome{notice: NoticeErrorSubmoduleCorrupt}, err
	}
	ancOB := revision.AncestryResult{IsAncestor: false}
	if ancOA.IsAncestor {
		ancOB, err = revision.IsAncestor(ctx, commitO, commitB)
		if err != nil {
			if isMissingSubmoduleObject(err) {
				return submoduleMergeOutcome{
					resultID: fallback,
					clean:    false,
					notice:   NoticeConflictSubmoduleNoHistory,
				}, nil
			}
			return submoduleMergeOutcome{notice: NoticeErrorSubmoduleCorrupt}, err
		}
	}
	if !ancOA.IsAncestor || !ancOB.IsAncestor {
		return submoduleMergeOutcome{
			resultID: fallback,
			clean:    false,
			notice:   NoticeConflictSubmoduleMayHaveRewinds,
		}, nil
	}

	ancAB, err := revision.IsAncestor(ctx, commitA, commitB)
	if err != nil {
		return submoduleMergeOutcome{notice: NoticeErrorSubmoduleCorrupt}, err
	}
	if ancAB.IsAncestor {
		return submoduleMergeOutcome{
			resultID: theirsID,
			clean:    true,
			notice:   NoticeFastForwardingSubmodule,
		}, nil
	}

	ancBA, err := revision.IsAncestor(ctx, commitB, commitA)
	if err != nil {
		return submoduleMergeOutcome{notice: NoticeErrorSubmoduleCorrupt}, err
	}
	if ancBA.IsAncestor {
		return submoduleMergeOutcome{
			resultID: oursID,
			clean:    true,
			notice:   NoticeFastForwardingSubmodule,
		}, nil
	}

	if inner {
		return submoduleMergeOutcome{
			resultID: fallback,
			clean:    false,
		}, nil
	}

	candidates, err := findSubmoduleFirstMerges(ctx, src, commitA, commitB)
	if err != nil {
		return submoduleMergeOutcome{notice: NoticeErrorSubmoduleCorrupt}, err
	}
	if len(candidates) == 0 {
		return submoduleMergeOutcome{
			resultID: fallback,
			clean:    false,
			notice:   NoticeConflictSubmodule,
		}, nil
	}
	return submoduleMergeOutcome{
		resultID:   fallback,
		clean:      false,
		notice:     NoticeConflictSubmodulePossibleResolve,
		candidates: candidates,
	}, nil
}

func findSubmoduleFirstMerges(
	ctx context.Context,
	src SubmoduleSource,
	commitA, commitB object.Commit,
) ([]object.ID, error) {
	if src.References == nil {
		return nil, nil
	}
	refReader, hasRefReader := reference.UnwrapAs[reference.Reader](src.References)

	var tips []object.Commit
	seenTip := make(map[object.ID]struct{})
	err := src.References.Each(ctx, "", func(ref reference.Ref) error {
		if ref.Broken {
			return nil
		}
		var targetID object.ID
		if ref.Value.IsSymbolic() {
			if !hasRefReader {
				return nil
			}
			n, nErr := reference.NewName(ref.Name)
			if nErr != nil {
				return nil
			}
			res, rErr := reference.ResolveWithOptions(ctx, refReader, n, reference.ResolveOptions{Validator: reference.AllowAllValidator()})
			if rErr != nil || res.Unborn {
				return nil
			}
			targetID = res.ID
		} else {
			targetID = ref.Value.TargetID()
		}
		if targetID.IsAbsent() {
			return nil
		}
		if _, dup := seenTip[targetID]; dup {
			return nil
		}
		c, ok, pErr := peelSubmoduleCommit(ctx, src.Objects, targetID)
		if pErr != nil {
			if errors.Is(pErr, object.ErrUnexpectedObjectType) {
				return nil
			}
			return pErr
		}
		if !ok {
			return nil
		}
		seenTip[c.ID()] = struct{}{}
		tips = append(tips, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(tips) == 0 {
		return nil, nil
	}

	// Exclude all ancestors of commitA (^commitA).
	ancOfA := make(map[object.ID]struct{})
	qA := []object.Commit{commitA}
	ancOfA[commitA.ID()] = struct{}{}
	for len(qA) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := qA[0]
		qA = qA[1:]
		parents, pErr := cur.Parents(ctx)
		if pErr != nil {
			if isMissingSubmoduleObject(pErr) {
				continue
			}
			return nil, pErr
		}
		for _, p := range parents {
			pid := p.ID()
			if _, seen := ancOfA[pid]; !seen {
				ancOfA[pid] = struct{}{}
				qA = append(qA, p)
			}
		}
	}

	// Collect reachable non-ancestor-of-A merge commits containing both commitA and commitB.
	visited := make(map[object.ID]struct{})
	var merges []object.Commit
	queue := append([]object.Commit(nil), tips...)
	for _, t := range tips {
		visited[t.ID()] = struct{}{}
	}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := queue[0]
		queue = queue[1:]
		cid := cur.ID()
		if _, excluded := ancOfA[cid]; excluded {
			continue
		}
		parents, pErr := cur.Parents(ctx)
		if pErr != nil {
			if isMissingSubmoduleObject(pErr) {
				continue
			}
			return nil, pErr
		}
		if len(parents) >= 2 {
			hasA, aErr := revision.IsAncestor(ctx, commitA, cur)
			if aErr != nil {
				return nil, aErr
			}
			if hasA.IsAncestor {
				hasB, bErr := revision.IsAncestor(ctx, commitB, cur)
				if bErr != nil {
					return nil, bErr
				}
				if hasB.IsAncestor {
					merges = append(merges, cur)
				}
			}
		}
		for _, p := range parents {
			pid := p.ID()
			if _, excluded := ancOfA[pid]; excluded {
				continue
			}
			if _, seen := visited[pid]; !seen {
				visited[pid] = struct{}{}
				queue = append(queue, p)
			}
		}
	}

	if len(merges) == 0 {
		return nil, nil
	}

	// Prune any merge commit that contains another candidate merge commit.
	var minimal []object.ID
	for i, m1 := range merges {
		containsAnother := false
		for j, m2 := range merges {
			if i == j || m1.ID() == m2.ID() {
				continue
			}
			anc, aErr := revision.IsAncestor(ctx, m2, m1)
			if aErr != nil {
				return nil, aErr
			}
			if anc.IsAncestor {
				containsAnother = true
				break
			}
		}
		if !containsAnother {
			minimal = append(minimal, m1.ID())
		}
	}
	return object.NormalizeIDSet(minimal), nil
}
