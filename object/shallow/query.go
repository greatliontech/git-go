package shallow

import (
	"context"
	"slices"
	"sync"

	"github.com/greatliontech/git-go/object"
)

type queryBoundaryCacheKey struct{}

type queryBoundaryEntry struct {
	source   Source
	boundary []object.ID
}

type queryBoundaryCache struct {
	mu      sync.Mutex
	entries []queryBoundaryEntry
}

// WithQueryCache attaches a per-operation [Source] boundary cache to ctx when
// one is not already present so repeated [ReadBoundaryCached] and
// [ResolveBoundary] calls against the same comparable [Source] reuse the first
// observed boundary slice.
func WithQueryCache(ctx context.Context) context.Context {
	if ctx == nil {
		panic("shallow: nil context.Context in WithQueryCache is misuse")
	}
	if ctx.Value(queryBoundaryCacheKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, queryBoundaryCacheKey{}, &queryBoundaryCache{})
}

// ReadBoundaryCached reads the shallow boundary from src, consulting and
// populating any query cache attached to ctx via [WithQueryCache] when src is
// comparable and returning an isolated slice copy so caller mutations do not
// affect cached entries.
func ReadBoundaryCached(ctx context.Context, src Source) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if src == nil {
		panic("shallow: nil Source in ReadBoundaryCached is misuse")
	}
	if fn, isFn := src.(SourceFunc); isFn && fn == nil {
		return nil, nil
	}
	comparable := sameComparableShallowSource(src, src)
	qbc, _ := ctx.Value(queryBoundaryCacheKey{}).(*queryBoundaryCache)
	if qbc != nil && comparable {
		qbc.mu.Lock()
		for _, ent := range qbc.entries {
			if sameComparableShallowSource(ent.source, src) {
				out := slices.Clone(ent.boundary)
				qbc.mu.Unlock()
				return out, nil
			}
		}
		qbc.mu.Unlock()
	}
	b, err := src.ShallowBoundary(ctx)
	if err != nil {
		return nil, err
	}
	if qbc != nil && comparable {
		cached := slices.Clone(b)
		qbc.mu.Lock()
		exists := false
		for _, ent := range qbc.entries {
			if sameComparableShallowSource(ent.source, src) {
				exists = true
				break
			}
		}
		if !exists {
			qbc.entries = append(qbc.entries, queryBoundaryEntry{
				source:   src,
				boundary: cached,
			})
		}
		qbc.mu.Unlock()
	}
	return slices.Clone(b), nil
}
