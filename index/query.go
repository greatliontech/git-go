package index

import (
	"context"
	"sync"

	"github.com/greatliontech/git-go/object"
)

type queryIndexCacheKey struct{}

type queryIndexEntry struct {
	reader Reader
	snap   Snapshot
}

type queryIndexCache struct {
	mu      sync.Mutex
	entries []queryIndexEntry
}

// WithQueryCache attaches a per-operation [Reader] snapshot cache to ctx when
// one is not already present so repeated [ReadIndexCached] calls against the
// same comparable [Reader] reuse the first snapshot.
func WithQueryCache(ctx context.Context) context.Context {
	if ctx == nil {
		panic("index: nil context.Context in WithQueryCache is misuse")
	}
	if ctx.Value(queryIndexCacheKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, queryIndexCacheKey{}, &queryIndexCache{})
}

func cloneCachedSnapshot(snap Snapshot) Snapshot {
	if snap.Index != nil {
		snap.Index = snap.Index.Clone()
	}
	return snap
}

// ReadIndexCached reads a [Snapshot] from r, consulting and populating any
// query cache attached to ctx via [WithQueryCache] when r is comparable and
// returning an isolated [Snapshot] copy so caller mutations do not affect
// cached entries.
func ReadIndexCached(ctx context.Context, r Reader) (Snapshot, error) {
	if ctx == nil {
		panic("index: nil context.Context in ReadIndexCached is misuse")
	}
	if r == nil {
		panic("index: nil Reader in ReadIndexCached is misuse")
	}
	comparable := SameReader(r, r)
	qic, _ := ctx.Value(queryIndexCacheKey{}).(*queryIndexCache)
	if qic != nil && comparable {
		qic.mu.Lock()
		for _, ent := range qic.entries {
			if SameReader(ent.reader, r) {
				snap := cloneCachedSnapshot(ent.snap)
				qic.mu.Unlock()
				return snap, nil
			}
		}
		qic.mu.Unlock()
	}
	snap, err := r.ReadIndex(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	if qic != nil && comparable {
		cached := cloneCachedSnapshot(snap)
		qic.mu.Lock()
		exists := false
		for _, ent := range qic.entries {
			if SameReader(ent.reader, r) {
				exists = true
				break
			}
		}
		if !exists {
			qic.entries = append(qic.entries, queryIndexEntry{reader: r, snap: cached})
		}
		qic.mu.Unlock()
	}
	return cloneCachedSnapshot(snap), nil
}

// LookupBlobOrSparseEntry resolves relPath in idx from [StageMerged] (or
// [StageOurs] when conflicted), descending into stage-0 `040000` sparse
// directory entries via objs when [Index.HasSparseDirs] is true.
//
// Missing entries, directory/gitlink leaves, and non-blob targets return
// `(nil, false, nil)`. When objs is nil and an entry or sparse subtree must be
// loaded, LookupBlobOrSparseEntry returns [*object.CapabilityUnavailableError].
func LookupBlobOrSparseEntry(ctx context.Context, idx *Index, objs object.Reader, relPath, subject string) (object.Blob, bool, error) {
	if ctx == nil {
		panic("index: nil context.Context in LookupBlobOrSparseEntry is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if idx == nil || relPath == "" {
		return nil, false, nil
	}

	entry, ok := idx.EntryStage(relPath, StageMerged)
	if !ok {
		entry, ok = idx.EntryStage(relPath, StageOurs)
	}
	if !ok {
		return lookupSparseSubtreeBlob(ctx, idx, objs, relPath, subject, false)
	}
	return loadIndexBlobEntry(ctx, entry, objs, subject)
}

// LookupStage0BlobOrSparseEntry resolves relPath in idx strictly from
// [StageMerged] (additionally requiring [Flags.SkipWorktree] when
// requireSkipWorktree is true), descending into stage-0 `040000` sparse
// directory entries marked [Flags.SkipWorktree] via objs when
// [Index.HasSparseDirs] is true.
func LookupStage0BlobOrSparseEntry(ctx context.Context, idx *Index, objs object.Reader, relPath, subject string, requireSkipWorktree bool) (object.Blob, bool, error) {
	if ctx == nil {
		panic("index: nil context.Context in LookupStage0BlobOrSparseEntry is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if idx == nil || relPath == "" {
		return nil, false, nil
	}
	if entry, ok := idx.Entry(relPath); ok {
		if requireSkipWorktree && !entry.Flags.SkipWorktree {
			return nil, false, nil
		}
		return loadIndexBlobEntry(ctx, entry, objs, subject)
	}
	return lookupSparseSubtreeBlob(ctx, idx, objs, relPath, subject, true)
}

func lookupSparseSubtreeBlob(ctx context.Context, idx *Index, objs object.Reader, relPath, subject string, requireDirSkipWorktree bool) (object.Blob, bool, error) {
	if !idx.HasSparseDirs() {
		return nil, false, nil
	}
	for i := 0; i < len(relPath); i++ {
		if relPath[i] != '/' {
			continue
		}
		dirKey := relPath[:i+1]
		se, found := idx.EntryStage(dirKey, StageMerged)
		if !found || se.Mode != object.ModeDir || (requireDirSkipWorktree && !se.Flags.SkipWorktree) {
			continue
		}
		rem := relPath[i+1:]
		if rem == "" {
			return nil, false, nil
		}
		if objs == nil {
			return nil, false, &object.CapabilityUnavailableError{
				Capability: "object.Reader",
				Subject:    subject,
			}
		}
		treeObj, tErr := objs.Object(ctx, se.ID)
		if tErr != nil {
			return nil, false, tErr
		}
		if treeObj.Kind() != object.KindTree {
			return nil, false, nil
		}
		subRoot, err := object.AsTree(treeObj, objs)
		if err != nil {
			return nil, false, err
		}
		return object.LookupTreeBlob(ctx, subRoot, objs, rem, subject)
	}
	return nil, false, nil
}

func loadIndexBlobEntry(ctx context.Context, entry Entry, objs object.Reader, subject string) (object.Blob, bool, error) {
	switch entry.Mode {
	case object.ModeRegular, object.ModeExecutable, object.ModeDeprecatedGroupWritable, object.ModeSymlink:
	default:
		return nil, false, nil
	}
	if objs == nil {
		return nil, false, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    subject,
		}
	}
	obj, err := objs.Object(ctx, entry.ID)
	if err != nil {
		return nil, false, err
	}
	if obj.Kind() != object.KindBlob {
		return nil, false, nil
	}
	blob, err := object.AsBlob(obj, objs)
	if err != nil {
		return nil, false, err
	}
	return blob, true, nil
}
