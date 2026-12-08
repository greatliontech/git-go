package multi

import "context"

// DefaultMaxAlternateDepth is Git's maximum alternate recursion depth (direct alternates
// at depth 0 through depth 5 inclusive).
const DefaultMaxAlternateDepth = 5

// AlternateCandidateNode describes one raw candidate alternate entry listed from a parent.
type AlternateCandidateNode[K comparable] struct {
	Key      K
	RawEntry string
}

// ResolvedAlternateNode describes one resolved alternate store node in depth-first order.
type ResolvedAlternateNode[K comparable, S any] struct {
	Key      K
	RawEntry string
	Depth    int
	Store    S
}

// ResolveAlternatesGraph performs a depth-first alternates walk from rootKey through
// maxDepth inclusive (direct alternates at depth 0), opening unvisited
// candidates and recursing into each admitted child before inspecting subsequent
// siblings.
func ResolveAlternatesGraph[K comparable, S any](
	ctx context.Context,
	rootKey K,
	maxDepth int,
	list func(ctx context.Context, parent K, depth int) ([]AlternateCandidateNode[K], error),
	open func(ctx context.Context, key K, rawEntry string, depth int) (store S, ok bool, err error),
) ([]ResolvedAlternateNode[K, S], error) {
	if list == nil || open == nil {
		panic("multi: nil list or open callback in ResolveAlternatesGraph is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if maxDepth < 0 {
		return nil, nil
	}

	visited := map[K]bool{rootKey: true}
	var out []ResolvedAlternateNode[K, S]

	var walk func(parent K, depth int) error
	walk = func(parent K, depth int) error {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if depth > maxDepth {
			return nil
		}
		candidates, err := list(ctx, parent, depth)
		if err != nil {
			return err
		}
		for _, cand := range candidates {
			if err := checkContext(ctx); err != nil {
				return err
			}
			if visited[cand.Key] {
				continue
			}
			store, ok, err := open(ctx, cand.Key, cand.RawEntry, depth)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			visited[cand.Key] = true
			out = append(out, ResolvedAlternateNode[K, S]{
				Key:      cand.Key,
				RawEntry: cand.RawEntry,
				Depth:    depth,
				Store:    store,
			})
			if depth < maxDepth {
				if err := walk(cand.Key, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := walk(rootKey, 0); err != nil {
		return nil, err
	}
	return out, nil
}
