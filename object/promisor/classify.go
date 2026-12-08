package promisor

import (
	"context"
	"errors"
	"io"
	"reflect"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// NewClassifierReader wraps base so any [object.ErrNotFound] or [object.ErrStale]
// miss on Object (or lazy Object.Size / Object.Open or StoredEntry lookup via
// [object.MemberReaderProvider]) is upgraded to [*PromisedError] when any
// [Source] or [Checker] discovered across base and its member
// readers reports the ID as promised.
func NewClassifierReader(base object.Reader) object.Reader {
	if base == nil {
		panic("promisor: nil object.Reader in NewClassifierReader is misuse")
	}
	cr := classifierReader{base: base}
	if f, ok := object.UnwrapAs[object.Formatter](base); ok {
		return &formatterClassifierReader{classifierReader: cr, fmt: f}
	}
	return &cr
}

type formatterClassifierReader struct {
	classifierReader
	fmt object.Formatter
}

func (r *formatterClassifierReader) Format() object.Format {
	return r.fmt.Format()
}

func (r *formatterClassifierReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.ObjectBoundTo(ctx, id, r)
}

func (r *formatterClassifierReader) ObjectBoundTo(ctx context.Context, id object.ID, bound object.Reader) (object.Object, error) {
	if bound == nil {
		bound = r
	}
	return r.classifierReader.ObjectBoundTo(ctx, id, bound)
}

// WrapClassifier wraps base with read-miss-to-[*PromisedError] classification
// and composite [Source] / [Checker] aggregation while
// preserving base's write and optional capabilities via [object.StoreUnwrapper]
// and [object.CapabilityInterceptor].
func WrapClassifier(base object.Store) object.Store {
	if base == nil {
		panic("promisor: nil object.Store in WrapClassifier is misuse")
	}
	return &classifierStore{
		classifierReader: classifierReader{base: base},
		store:            base,
	}
}

// PromisedIDMap discovers all [Source] and [Checker] members
// across r (and its [object.MemberReaderProvider] tiers) and returns a map from
// each absent promised object ID to its promising source ID, excluding IDs
// already held in r.
func PromisedIDMap(ctx context.Context, r object.Reader) (map[object.ID]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if r == nil {
		panic("promisor: nil object.Reader in PromisedIDMap is misuse")
	}
	return collectPromisedIDMap(WithoutFetch(ctx), r)
}

func isHeldWithoutFetch(ctx context.Context, r object.Reader, id object.ID) (bool, error) {
	if !id.IsSet() || id.IsNull() {
		return false, nil
	}
	if c, ok := object.UnwrapAs[object.Checker](r); ok {
		return c.Has(ctx, id)
	}
	_, err := r.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) || errors.Is(err, ErrPromised) {
		return false, nil
	}
	return false, err
}

func discoverPromisorMembers(ctx context.Context, root any) ([]any, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	var out []any
	var visited []any
	alreadySeen := func(v any) bool {
		if v == nil {
			return true
		}
		rv := reflect.ValueOf(v)
		if !rv.Comparable() {
			return false
		}
		for _, prev := range visited {
			if prev == v {
				return true
			}
		}
		visited = append(visited, v)
		return false
	}

	var walk func(curr any, depth int) error
	walk = func(curr any, depth int) error {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if curr == nil || depth > 64 {
			return nil
		}
		if _, isTail := curr.(missClassifierReader); isTail {
			return nil
		}
		if alreadySeen(curr) {
			return nil
		}
		switch c := curr.(type) {
		case *classifierStore:
			return walk(c.store, depth+1)
		case *formatterClassifierReader:
			return walk(c.base, depth+1)
		case *classifierReader:
			return walk(c.base, depth+1)
		}

		_, hasMapper := curr.(PromisedIDMapper)
		_, hasSource := curr.(Source)
		_, hasChecker := curr.(Checker)
		_, hasEvidence := curr.(EvidenceProvider)
		_, hasConfigured := curr.(ConfiguredReporter)
		if hasMapper || hasSource || hasChecker || hasEvidence || hasConfigured {
			out = append(out, curr)
		}

		interceptedPromisor := false
		if gci, ok := curr.(object.GuardedCapabilityInterceptor); ok {
			prevLen := len(out)
			for _, gc := range gci.GuardedInterceptedCapabilities() {
				val, mask := object.UnwrapGuardedCapability(gc)
				if val == nil || mask&object.RestrictAll != 0 {
					continue
				}
				if err := walk(val, depth+1); err != nil {
					return err
				}
			}
			interceptedPromisor = len(out) > prevLen
		} else if ci, ok := curr.(object.CapabilityInterceptor); ok {
			prevLen := len(out)
			for _, capVal := range ci.InterceptedCapabilities() {
				val, mask := object.UnwrapGuardedCapability(capVal)
				if val == nil || mask&object.RestrictAll != 0 {
					continue
				}
				if err := walk(val, depth+1); err != nil {
					return err
				}
			}
			interceptedPromisor = len(out) > prevLen
		}
		restrictAll := false
		if cr, hasRestrictor := curr.(object.CapabilityRestrictor); hasRestrictor {
			restrictAll = cr.CapabilityRestrictions()&object.RestrictAll != 0
		}
		if restrictAll {
			return nil
		}
		if !interceptedPromisor {
			if au, ok := curr.(object.AnyUnwrapper); ok {
				if next := au.UnwrapDecorator(); next != nil {
					if err := walk(next, depth+1); err != nil {
						return err
					}
				}
			}
			if next := object.UnwrapStore(curr); next != nil {
				if err := walk(next, depth+1); err != nil {
					return err
				}
			}
		}
		if cmp, ok := curr.(object.ContextMemberReaderProvider); ok {
			members, err := cmp.MemberReadersContext(ctx)
			if err != nil {
				return err
			}
			for _, m := range members {
				if err := walk(m, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if mp, ok := curr.(object.MemberReaderProvider); ok {
			for _, m := range mp.MemberReaders() {
				if err := walk(m, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := walk(root, 0); err != nil {
		return nil, err
	}
	return out, nil
}

type readOnlyPromisorSource struct {
	src Source
}

func (s readOnlyPromisorSource) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	return s.src.PromisorObjects(ctx)
}

func (s readOnlyPromisorSource) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	return s.src.PromisedIDs(ctx)
}

// DiscoverSources returns all distinct read-only [Source] views reachable across
// r's decorator unwrap chain and composite member reader tiers.
func DiscoverSources(ctx context.Context, r object.Reader) ([]Source, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, nil
	}
	members, err := discoverPromisorMembers(ctx, r)
	if err != nil {
		return nil, err
	}
	var sources []Source
	for _, m := range members {
		if ps, ok := m.(Source); ok && ps != nil {
			sources = append(sources, readOnlyPromisorSource{src: ps})
		}
	}
	return sources, nil
}

func collectPromisedIDMap(localCtx context.Context, base object.Reader) (map[object.ID]object.ID, error) {
	members, err := discoverPromisorMembers(localCtx, base)
	if err != nil {
		return nil, err
	}
	candidates := make(map[object.ID]object.ID)
	var candidateOrder []object.ID
	record := func(targetID, srcID object.ID) {
		if !targetID.IsSet() || targetID.IsNull() {
			return
		}
		if _, exists := candidates[targetID]; !exists {
			candidates[targetID] = srcID
			candidateOrder = append(candidateOrder, targetID)
		}
	}

	for _, m := range members {
		if err := checkContext(localCtx); err != nil {
			return nil, err
		}
		if pm, ok := m.(PromisedIDMapper); ok {
			mMap, err := pm.PromisedIDMap(localCtx)
			if err != nil {
				return nil, err
			}
			keys := make([]object.ID, 0, len(mMap))
			for id := range mMap {
				keys = append(keys, id)
			}
			object.SortIDs(keys)
			for _, id := range keys {
				record(id, mMap[id])
			}
			continue
		}
		if ps, ok := m.(Source); ok {
			ids, err := ps.PromisedIDs(localCtx)
			if err != nil {
				return nil, err
			}
			pc, hasChecker := m.(Checker)
			for _, id := range ids {
				var srcID object.ID
				if hasChecker {
					sID, ok, cErr := pc.IsPromised(localCtx, id)
					if cErr != nil {
						return nil, cErr
					}
					if ok {
						srcID = sID
					}
				}
				record(id, srcID)
			}
		}
	}

	promised := make(map[object.ID]object.ID, len(candidates))
	for _, targetID := range candidateOrder {
		held, err := isHeldWithoutFetch(localCtx, base, targetID)
		if err != nil {
			return nil, err
		}
		if !held {
			promised[targetID] = candidates[targetID]
		}
	}
	return promised, nil
}

type classifierReader struct {
	base object.Reader
}

type classifierStore struct {
	classifierReader
	store object.Store
}

type classifierPromisorStore struct {
	cs *classifierStore
	ps Persister
}

func (p classifierPromisorStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	return p.cs.PromisorObjects(ctx)
}

func (p classifierPromisorStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	return p.cs.PromisedIDs(ctx)
}

func (p classifierPromisorStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	return p.ps.PersistPromisor(ctx, objs...)
}

type missClassifierReader struct {
	r *classifierReader
}

func (m missClassifierReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return nil, m.r.mapMiss(ctx, id, &object.MissingObjectError{ID: id})
}

var (
	_ object.Reader                      = (*classifierReader)(nil)
	_ object.BoundObjectReader           = (*classifierReader)(nil)
	_ Source                             = (*classifierReader)(nil)
	_ Checker                            = (*classifierReader)(nil)
	_ PromisedIDMapper                   = (*classifierReader)(nil)
	_ EvidenceProvider                   = (*classifierReader)(nil)
	_ object.StoreUnwrapper              = (*classifierReader)(nil)
	_ object.CapabilityInterceptor       = (*classifierReader)(nil)
	_ object.MemberReaderProvider        = (*classifierReader)(nil)
	_ object.ContextMemberReaderProvider = (*classifierReader)(nil)

	_ object.Store                       = (*classifierStore)(nil)
	_ object.BoundObjectReader           = (*classifierStore)(nil)
	_ Source                             = (*classifierStore)(nil)
	_ Checker                            = (*classifierStore)(nil)
	_ PromisedIDMapper                   = (*classifierStore)(nil)
	_ EvidenceProvider                   = (*classifierStore)(nil)
	_ object.StoreUnwrapper              = (*classifierStore)(nil)
	_ object.CapabilityInterceptor       = (*classifierStore)(nil)
	_ object.MemberReaderProvider        = (*classifierStore)(nil)
	_ object.ContextMemberReaderProvider = (*classifierStore)(nil)
)

type classifierStoredSizer struct {
	r *classifierReader
}

func (s classifierStoredSizer) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	sz, err := object.StoredSize(ctx, s.r.base, id)
	if err != nil {
		return 0, s.r.mapMiss(ctx, id, err)
	}
	return sz, nil
}

func (r *classifierReader) UnwrapStore() object.Reader {
	if r == nil {
		return nil
	}
	return r.base
}

func (r *classifierReader) InterceptedCapabilities() []any {
	if r == nil || r.base == nil {
		return nil
	}
	if supportsStoredSize(r.base) {
		return []any{classifierStoredSizer{r: r}}
	}
	return nil
}

func (r *classifierReader) MemberReadersContext(ctx context.Context) ([]object.Reader, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if r == nil || r.base == nil {
		return nil, nil
	}
	var baseMembers []object.Reader
	if cmp, ok := r.base.(object.ContextMemberReaderProvider); ok {
		var err error
		baseMembers, err = cmp.MemberReadersContext(ctx)
		if err != nil {
			return nil, err
		}
	} else if mp, ok := r.base.(object.MemberReaderProvider); ok {
		baseMembers = mp.MemberReaders()
	} else {
		baseMembers = []object.Reader{r.base}
	}
	out := make([]object.Reader, 0, len(baseMembers)+1)
	out = append(out, baseMembers...)
	out = append(out, missClassifierReader{r: r})
	return out, nil
}

func (r *classifierReader) MemberReaders() []object.Reader {
	members, _ := r.MemberReadersContext(context.Background())
	return members
}

func (r *classifierReader) findPromisedSource(localCtx context.Context, id object.ID) (object.ID, bool, error) {
	members, err := discoverPromisorMembers(localCtx, r.base)
	if err != nil {
		return object.ID{}, false, err
	}
	for _, m := range members {
		if err := checkContext(localCtx); err != nil {
			return object.ID{}, false, err
		}
		if pc, ok := m.(Checker); ok {
			srcID, promised, err := pc.IsPromised(localCtx, id)
			if err != nil || promised {
				return srcID, promised, err
			}
			continue
		}
		if pm, ok := m.(PromisedIDMapper); ok {
			mMap, err := pm.PromisedIDMap(localCtx)
			if err != nil {
				return object.ID{}, false, err
			}
			if srcID, ok := mMap[id]; ok {
				return srcID, true, nil
			}
			continue
		}
		if ps, ok := m.(Source); ok {
			ids, err := ps.PromisedIDs(localCtx)
			if err != nil {
				return object.ID{}, false, err
			}
			if slices.Contains(ids, id) {
				return object.ID{}, true, nil
			}
		}
	}
	return object.ID{}, false, nil
}

func (r *classifierReader) mapMiss(ctx context.Context, id object.ID, err error) error {
	if err == nil {
		return nil
	}
	if (errors.Is(err, object.ErrNotFound) || errors.Is(err, object.ErrStale)) && id.IsSet() && !id.IsNull() {
		localCtx := WithoutFetch(ctx)
		if errors.Is(err, object.ErrStale) {
			if held, hErr := isHeldWithoutFetch(localCtx, r.base, id); hErr != nil {
				return object.AttachSourceErrorID(id, hErr)
			} else if held {
				return object.AttachSourceErrorID(id, err)
			}
		}
		srcID, promised, pErr := r.findPromisedSource(localCtx, id)
		if pErr != nil {
			return object.AttachSourceErrorID(id, pErr)
		}
		if promised {
			return &PromisedError{
				ID:       id,
				SourceID: srcID,
				Reason:   "object is promised by a promisor source",
			}
		}
	}
	return object.AttachSourceErrorID(id, err)
}

func (r *classifierReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.ObjectBoundTo(ctx, id, r)
}

func (r *classifierReader) ObjectBoundTo(ctx context.Context, id object.ID, bound object.Reader) (object.Object, error) {
	if bound == nil {
		bound = r
	}
	obj, err := r.base.Object(ctx, id)
	if err != nil {
		return nil, r.mapMiss(ctx, id, err)
	}
	boundOrig := object.BindReader(obj, bound)
	lazyObj, err := object.NewLazyObject(obj.ID(), obj.Kind(), &classifierContent{
		reader: r,
		id:     obj.ID(),
		inner:  boundOrig,
	}, bound)
	if err != nil {
		return nil, r.mapMiss(ctx, id, err)
	}
	return wrapClassifiedObject(lazyObj, boundOrig, r, bound), nil
}

type classifierContent struct {
	reader *classifierReader
	id     object.ID
	inner  object.Object
}

func (c *classifierContent) Size(ctx context.Context) (uint64, error) {
	sz, err := c.inner.Size(ctx)
	if err != nil {
		return 0, c.reader.mapMiss(ctx, c.id, err)
	}
	return sz, nil
}

func (c *classifierContent) Open(ctx context.Context) (io.ReadCloser, error) {
	rc, err := c.inner.Open(ctx)
	if err != nil {
		return nil, c.reader.mapMiss(ctx, c.id, err)
	}
	return rc, nil
}

func (c *classifierContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	rc, sz, err := object.OpenContentSized(ctx, c.inner)
	if err != nil {
		return nil, 0, c.reader.mapMiss(ctx, c.id, err)
	}
	return rc, sz, nil
}

type (
	classifiedBlob struct {
		object.Blob
		orig   object.Object
		reader *classifierReader
		bound  object.Reader
	}
	classifiedTree struct {
		object.Tree
		orig   object.Object
		reader *classifierReader
		bound  object.Reader
	}
	classifiedCommit struct {
		object.Commit
		orig   object.Object
		reader *classifierReader
		bound  object.Reader
	}
	classifiedTag struct {
		object.Tag
		orig   object.Object
		reader *classifierReader
		bound  object.Reader
	}
)

var (
	_ object.BoundReaderProvider = (*classifiedBlob)(nil)
	_ object.BoundReaderProvider = (*classifiedTree)(nil)
	_ object.BoundReaderProvider = (*classifiedCommit)(nil)
	_ object.BoundReaderProvider = (*classifiedTag)(nil)
	_ object.SizedOpener         = (*classifiedBlob)(nil)
	_ object.SizedOpener         = (*classifiedTree)(nil)
	_ object.SizedOpener         = (*classifiedCommit)(nil)
	_ object.SizedOpener         = (*classifiedTag)(nil)
)

func (b *classifiedBlob) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	return object.OpenContentSized(ctx, b.Blob)
}
func (t *classifiedTree) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	return object.OpenContentSized(ctx, t.Tree)
}
func (c *classifiedCommit) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	return object.OpenContentSized(ctx, c.Commit)
}
func (t *classifiedTag) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	return object.OpenContentSized(ctx, t.Tag)
}

func wrapClassifiedObject(lazyObj, orig object.Object, r *classifierReader, bound object.Reader) object.Object {
	switch lazyObj.Kind() {
	case object.KindTree:
		return &classifiedTree{Tree: lazyObj.(object.Tree), orig: orig, reader: r, bound: bound}
	case object.KindCommit:
		return &classifiedCommit{Commit: lazyObj.(object.Commit), orig: orig, reader: r, bound: bound}
	case object.KindTag:
		return &classifiedTag{Tag: lazyObj.(object.Tag), orig: orig, reader: r, bound: bound}
	default:
		return &classifiedBlob{Blob: lazyObj.(object.Blob), orig: orig, reader: r, bound: bound}
	}
}

func (b *classifiedBlob) UnwrapObject() object.Object { return b.orig }
func (b *classifiedBlob) BoundReader() object.Reader {
	if b == nil {
		return nil
	}
	return b.bound
}
func (b *classifiedBlob) BindReader(next object.Reader) object.Object {
	if next == nil || object.SameReader(b.bound, next) {
		return b
	}
	reboundOrig := object.BindReader(b.orig, next)
	return &classifiedBlob{
		Blob:   b.Blob,
		orig:   reboundOrig,
		reader: b.reader,
		bound:  next,
	}
}

func (t *classifiedTree) UnwrapObject() object.Object { return t.orig }
func (t *classifiedTree) BoundReader() object.Reader {
	if t == nil {
		return nil
	}
	return t.bound
}
func (t *classifiedTree) BindReader(next object.Reader) object.Object {
	if next == nil || object.SameReader(t.bound, next) {
		return t
	}
	reboundOrig := object.BindReader(t.orig, next)
	return &classifiedTree{
		Tree:   object.BindReader(t.Tree, next).(object.Tree),
		orig:   reboundOrig,
		reader: t.reader,
		bound:  next,
	}
}

func (c *classifiedCommit) UnwrapObject() object.Object { return c.orig }
func (c *classifiedCommit) BoundReader() object.Reader {
	if c == nil {
		return nil
	}
	return c.bound
}
func (c *classifiedCommit) Parents(ctx context.Context) ([]object.Commit, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if oc, ok := c.orig.(object.Commit); ok {
		parents, err := oc.Parents(ctx)
		if err != nil {
			return nil, c.reader.mapMiss(ctx, c.ID(), err)
		}
		if c.bound != nil {
			out := make([]object.Commit, len(parents))
			for i, p := range parents {
				out[i] = object.BindReader(p, c.bound).(object.Commit)
			}
			return out, nil
		}
		return parents, nil
	}
	return c.Commit.Parents(ctx)
}
func (c *classifiedCommit) BindReader(next object.Reader) object.Object {
	if next == nil || object.SameReader(c.bound, next) {
		return c
	}
	reboundOrig := object.BindReader(c.orig, next)
	return &classifiedCommit{
		Commit: object.BindReader(c.Commit, next).(object.Commit),
		orig:   reboundOrig,
		reader: c.reader,
		bound:  next,
	}
}

func (t *classifiedTag) UnwrapObject() object.Object { return t.orig }
func (t *classifiedTag) BoundReader() object.Reader {
	if t == nil {
		return nil
	}
	return t.bound
}
func (t *classifiedTag) BindReader(next object.Reader) object.Object {
	if next == nil || object.SameReader(t.bound, next) {
		return t
	}
	reboundOrig := object.BindReader(t.orig, next)
	return &classifiedTag{
		Tag:    object.BindReader(t.Tag, next).(object.Tag),
		orig:   reboundOrig,
		reader: t.reader,
		bound:  next,
	}
}

func (r *classifierReader) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	localCtx := WithoutFetch(ctx)
	members, err := discoverPromisorMembers(localCtx, r.base)
	if err != nil {
		return nil, err
	}
	var candidateIDs []object.ID
	for _, m := range members {
		if ps, ok := m.(Source); ok {
			ids, err := ps.PromisorObjects(localCtx)
			if err != nil {
				return nil, err
			}
			candidateIDs = append(candidateIDs, ids...)
		}
	}
	norm := object.NormalizeIDSet(candidateIDs)
	var held []object.ID
	for _, id := range norm {
		ok, err := isHeldWithoutFetch(localCtx, r.base, id)
		if err != nil {
			return nil, err
		}
		if ok {
			held = append(held, id)
		}
	}
	return held, nil
}

func (r *classifierReader) PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return collectPromisedIDMap(WithoutFetch(ctx), r.base)
}

func (r *classifierReader) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	m, err := r.PromisedIDMap(ctx)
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

func (r *classifierReader) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	if f, ok := object.UnwrapAs[object.Formatter](r.base); ok && f.Format().Valid() {
		if id.IsSet() && id.Format() != f.Format() {
			return object.ID{}, false, &object.FormatMismatchError{Expected: f.Format(), Actual: id.Format(), ID: id}
		}
	}
	if err := checkContext(ctx); err != nil {
		return object.ID{}, false, err
	}
	if !id.IsSet() || id.IsNull() {
		return object.ID{}, false, nil
	}
	localCtx := WithoutFetch(ctx)
	held, err := isHeldWithoutFetch(localCtx, r.base, id)
	if err != nil || held {
		return object.ID{}, false, err
	}
	return r.findPromisedSource(localCtx, id)
}

func (r *classifierReader) HasPromisorEvidence(ctx context.Context) (string, bool, error) {
	if err := checkContext(ctx); err != nil {
		return "", false, err
	}
	localCtx := WithoutFetch(ctx)
	members, err := discoverPromisorMembers(localCtx, r.base)
	if err != nil {
		return "", false, err
	}
	for _, m := range members {
		if ep, ok := m.(EvidenceProvider); ok {
			ev, present, err := ep.HasPromisorEvidence(localCtx)
			if err != nil || present {
				return ev, present, err
			}
		}
	}
	pObjs, err := r.PromisorObjects(localCtx)
	if err != nil {
		return "", false, err
	}
	if len(pObjs) > 0 {
		return "promisor", true, nil
	}
	pIDs, err := r.PromisedIDs(localCtx)
	if err != nil {
		return "", false, err
	}
	if len(pIDs) > 0 {
		return "promisor", true, nil
	}
	return "", false, nil
}

func (s *classifierStore) UnwrapStore() object.Reader {
	if s == nil {
		return nil
	}
	return s.store
}

func (s *classifierStore) InterceptedCapabilities() []any {
	if s == nil || s.store == nil {
		return nil
	}
	var caps []any
	if ps, ok := object.UnwrapAs[Persister](s.store); ok {
		caps = append(caps, classifierPromisorStore{cs: s, ps: ps})
	}
	if supportsStoredSize(s.store) {
		caps = append(caps, classifierStoredSizer{r: &s.classifierReader})
	}
	return caps
}

func (s *classifierStore) Format() object.Format { return s.store.Format() }

func (s *classifierStore) Has(ctx context.Context, id object.ID) (bool, error) {
	return s.store.Has(ctx, id)
}

func (s *classifierStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return s.ObjectBoundTo(ctx, id, s)
}

func (s *classifierStore) ObjectBoundTo(ctx context.Context, id object.ID, bound object.Reader) (object.Object, error) {
	if bound == nil {
		bound = s
	}
	return s.classifierReader.ObjectBoundTo(ctx, id, bound)
}

func (s *classifierStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return s.store.ResolvePrefix(ctx, hexPrefix)
}

func (s *classifierStore) Each(ctx context.Context, fn func(object.ID) error) error {
	return s.store.Each(ctx, fn)
}

func (s *classifierStore) Persist(ctx context.Context, objs ...object.Object) error {
	return s.store.Persist(ctx, objs...)
}
