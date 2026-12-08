package objpack

import (
	"cmp"
	"context"
	"maps"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
)

// PromisorRefs parses and returns the reference entries recorded in p's
// `.promisor` sidecar file, or nil when p is not a promisor pack or the sidecar
// is empty.
func (p *Packfile) PromisorRefs() []promisor.Ref {
	if p == nil || !p.promisor {
		return nil
	}
	var (
		data []byte
		err  error
	)
	if p.tree != nil {
		data, err = p.tree.ReadFile(context.Background(), p.promisorPath)
	} else {
		_, data, err = fsio.ReadNonDir(p.promisorPath)
	}
	if err != nil || len(data) == 0 {
		return nil
	}
	return promisor.ParseFile(p.format, data)
}

// PromisedLinkMap returns a map from every object ID promised by p (via its
// `.promisor` sidecar or direct links from non-blob entries in p) to the
// referencing promisor object ID.
func (p *Packfile) PromisedLinkMap(ctx context.Context) (map[object.ID]object.ID, error) {
	if p == nil || !p.promisor {
		return nil, nil
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	promised := make(map[object.ID]object.ID)
	for _, ref := range p.PromisorRefs() {
		if _, exists := promised[ref.ID]; !exists {
			promised[ref.ID] = ref.ID
		}
	}
	if p.promisedCache != nil {
		p.promisedCache.mu.Lock()
		cached := maps.Clone(p.promisedCache.links)
		p.promisedCache.mu.Unlock()
		if cached != nil {
			for id, srcID := range cached {
				if _, exists := promised[id]; !exists {
					promised[id] = srcID
				}
			}
			return promised, nil
		}
	}
	entryLinks := make(map[object.ID]object.ID)
	for idxPos := range p.idx.Count() {
		entry := p.idx.Entry(idxPos)
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		kind, _, _, rErr := p.ResolveEntryAt(ctx, uint32(idxPos), entry.Offset, entry.ID, false)
		if rErr != nil {
			return nil, rErr
		}
		if kind == object.KindBlob {
			continue
		}
		_, _, payload, rErr := p.ResolveEntryAt(ctx, uint32(idxPos), entry.Offset, entry.ID, true)
		if rErr != nil {
			return nil, rErr
		}
		promisor.RecordPromisedLinks(entryLinks, p.format, entry.ID, kind, payload)
	}
	if p.promisedCache != nil {
		p.promisedCache.mu.Lock()
		p.promisedCache.links = maps.Clone(entryLinks)
		p.promisedCache.mu.Unlock()
	}
	for id, srcID := range entryLinks {
		if _, exists := promised[id]; !exists {
			promised[id] = srcID
		}
	}
	return promised, nil
}

// IsPromisorObject reports whether id is indexed in at least one active promisor
// packfile in s.
func (s *Store) IsPromisorObject(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	if err := s.checkClosed(); err != nil {
		return false, err
	}
	for _, pf := range s.Packfiles() {
		if pf.promisor {
			if _, _, ok := pf.idx.Lookup(id); ok {
				return true, nil
			}
		}
	}
	return false, nil
}

// PromisorObjects rescans s and returns the sorted distinct object IDs stored in
// active promisor packfiles.
func (s *Store) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.Rescan(ctx); err != nil {
		return nil, err
	}
	seen := make(map[object.ID]struct{})
	var ids []object.ID
	for _, pf := range s.Packfiles() {
		if !pf.Promisor() {
			continue
		}
		idx := pf.Index()
		for i := range idx.Count() {
			e := idx.Entry(i)
			if _, ok := seen[e.ID]; !ok {
				seen[e.ID], ids = struct{}{}, append(ids, e.ID)
			}
		}
	}
	object.SortIDs(ids)
	return ids, nil
}

// PromisedIDMap rescans s and returns a map from each missing object ID promised
// by active promisor packs to a promisor object ID referencing it.
func (s *Store) PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.Rescan(ctx); err != nil {
		return nil, err
	}
	pfs := s.Packfiles()
	isHeld := func(id object.ID) bool {
		for _, pf := range pfs {
			if _, _, ok := pf.Lookup(id); ok {
				return true
			}
		}
		return false
	}
	promised := make(map[object.ID]object.ID)
	for _, pf := range pfs {
		if !pf.Promisor() {
			continue
		}
		s.wirePackfileBaseReader(pf)
		pfLinks, err := pf.PromisedLinkMap(ctx)
		if err != nil {
			return nil, err
		}
		for id, srcID := range pfLinks {
			if isHeld(id) {
				continue
			}
			if _, exists := promised[id]; !exists {
				promised[id] = srcID
			}
		}
	}
	return promised, nil
}

// PromisedIDs returns the sorted missing object IDs promised by active promisor
// packs in s.
func (s *Store) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	m, err := s.PromisedIDMap(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]object.ID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	return ids, nil
}

// IsPromised reports whether id is a missing object promised by an active
// promisor pack in s, returning the referencing promisor object ID when true.
func (s *Store) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	if s.format.Valid() && id.IsSet() && id.Format() != s.format {
		return object.ID{}, false, &object.FormatMismatchError{Expected: s.format, Actual: id.Format(), ID: id}
	}
	if err := checkContext(ctx); err != nil {
		return object.ID{}, false, err
	}
	if !id.IsSet() || id.IsNull() {
		return object.ID{}, false, nil
	}
	m, err := s.PromisedIDMap(ctx)
	if err != nil {
		return object.ID{}, false, err
	}
	srcID, ok := m[id]
	return srcID, ok, nil
}

// PromisorRefs returns the deduplicated union of promisor ref records across
// active promisor packs in the store.
func (s *Store) PromisorRefs(ctx context.Context) ([]promisor.Ref, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.Rescan(ctx); err != nil {
		return nil, err
	}
	var merged []promisor.Ref
	for _, pf := range s.Packfiles() {
		if pf.Promisor() {
			merged = promisor.UnionRefs(merged, pf.PromisorRefs())
		}
	}
	return merged, nil
}

// HasPromisorEvidence reports the first active promisor pack sidecar path (or
// pack stem) when any active packfile carries the promisor mark.
func (s *Store) HasPromisorEvidence(ctx context.Context) (string, bool, error) {
	if err := checkContext(ctx); err != nil {
		return "", false, err
	}
	if err := s.Rescan(ctx); err != nil {
		return "", false, err
	}
	for _, pf := range s.Packfiles() {
		if pf.Promisor() {
			return cmp.Or(pf.PromisorPath(), pf.Name()), true, nil
		}
	}
	return "", false, nil
}
