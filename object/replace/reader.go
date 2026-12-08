// Package replace provides an opt-in [object.Reader] decorator ([NewReader])
// and immutable replacement mapping ([Map], [LoadFromRefs]) for Git replacement
// references ("refs/replace/<id>").
//
// Replacement interpretation is strictly opt-in: unwrapped object readers,
// verifying readers placed below [Reader], and object writers retain their
// original object-ID and stored-content rules without consulting replacements,
// while [Reader.ResolvePrefix] and [Reader.Each] delegate directly to the
// underlying source without inventing held originals or hiding targets.
//
// On lookup ([Reader.Object], [Reader.Has]), [Reader] follows up to [MaxDepth]
// (4) replacement edges in its captured immutable [Map], refusing cycles,
// self-replacements, and fifth edges with [*ChainRefusedError], reading every
// traversed original and target through the unwrapped [object.Reader] to verify
// equal [object.Kind] (failing with [*TypeMismatchError] on mismatch), and
// streaming payload bytes directly from the selected object while retaining
// both requested and selected [object.ID] values via [ProvenanceObject] and
// [Provenance].
package replace

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// Source is implemented by replacement-aware [object.Reader] decorators so
// callers walking a reader chain step-by-step can detect whether active object
// replacements are configured.
type Source interface {
	HasActiveReplacements() bool
}

// ProvenanceObject is implemented by [object.Object] handles returned by
// [Reader.Object], retaining both the requested object ID ([object.Object.ID]
// and [ProvenanceObject.RequestedID]) and the underlying selected object ID
// ([ProvenanceObject.SelectedID]).
type ProvenanceObject interface {
	object.Object
	RequestedID() object.ID
	SelectedID() object.ID
	Replaced() bool
	ReplacementChain() []object.ID
}

// Provenance returns the requested ID, selected ID, and whether
// replacement occurred for obj. For any non-nil [object.Object] not carrying
// replacement provenance, it returns (obj.ID(), obj.ID(), false).
func Provenance(obj object.Object) (requested, selected object.ID, replaced bool) {
	if obj == nil {
		return object.ID{}, object.ID{}, false
	}
	cur := obj
	for range 16 {
		if po, ok := cur.(ProvenanceObject); ok {
			return po.RequestedID(), po.SelectedID(), po.Replaced()
		}
		u, ok := cur.(interface{ UnwrapObject() object.Object })
		if !ok {
			break
		}
		next := u.UnwrapObject()
		if next == nil {
			break
		}
		cur = next
	}
	id := obj.ID()
	return id, id, false
}

// Reader is an opt-in [object.Reader] decorator that resolves object lookups
// through an immutable replacement [*Map].
type Reader struct {
	base    object.Reader
	format  object.Format
	mapping *Map
}

var (
	_ Source                       = (*Reader)(nil)
	_ object.Formatter             = (*Reader)(nil)
	_ object.Checker               = (*Reader)(nil)
	_ object.Reader                = (*Reader)(nil)
	_ object.PrefixResolver        = (*Reader)(nil)
	_ object.Scanner               = (*Reader)(nil)
	_ object.StoreUnwrapper        = (*Reader)(nil)
	_ object.CapabilityInterceptor = (*Reader)(nil)
	_ object.CapabilityRestrictor  = (*Reader)(nil)
)

// NewReader constructs a replacing [*Reader] over base and mapping.
// If mapping is nil, an empty [*Map] is constructed using base's [object.Formatter].
func NewReader(base object.Reader, mapping *Map) (*Reader, error) {
	if base == nil {
		panic("replace: nil object.Reader is misuse")
	}
	var baseFormat object.Format
	if f, ok := object.UnwrapAs[object.Formatter](base); ok {
		baseFormat = f.Format()
		if baseFormat != object.FormatUnset && !baseFormat.Valid() {
			return nil, &object.InvalidIDError{Format: baseFormat}
		}
	}
	if mapping == nil {
		if !baseFormat.Valid() {
			return nil, &object.InvalidIDError{Format: baseFormat}
		}
		empty, err := NewMap(baseFormat)
		if err != nil {
			return nil, err
		}
		mapping = empty
	} else {
		if !mapping.Format().Valid() {
			return nil, &object.InvalidIDError{Format: mapping.Format()}
		}
		if baseFormat.Valid() && mapping.Format() != baseFormat {
			return nil, &object.FormatMismatchError{
				Expected: baseFormat,
				Actual:   mapping.Format(),
			}
		}
	}
	return &Reader{
		base:    base,
		format:  mapping.Format(),
		mapping: mapping,
	}, nil
}

// MustNewReader is like [NewReader] but panics if construction fails.
func MustNewReader(base object.Reader, mapping *Map) *Reader {
	r, err := NewReader(base, mapping)
	if err != nil {
		panic(err)
	}
	return r
}

// Format returns the repository hash format of r, or [object.FormatUnset] if r is nil.
func (r *Reader) Format() object.Format {
	if r == nil {
		return object.FormatUnset
	}
	return r.format
}

// Mapping returns the immutable replacement [*Map] captured by r.
func (r *Reader) Mapping() *Map {
	if r == nil {
		return nil
	}
	return r.mapping
}

// HasActiveReplacements reports whether r carries at least one replacement entry.
func (r *Reader) HasActiveReplacements() bool {
	return r != nil && r.mapping != nil && r.mapping.Len() > 0
}

// UnwrapStore returns the underlying unwrapped [object.Reader].
func (r *Reader) UnwrapStore() object.Reader {
	if r == nil {
		return nil
	}
	return r.base
}

// CapabilityRestrictions withholds concrete underlying types, mutating store
// capabilities, and maintenance mutations through a read-only [*Reader], and
// additionally withholds unreplaced topology, stored-size, and raw-entry
// accelerators whenever active replacements are configured.
func (r *Reader) CapabilityRestrictions() object.CapabilityRestriction {
	mask := object.RestrictConcrete |
		object.RestrictUnvalidatedWrites |
		object.RestrictDeletes |
		object.RestrictMaintenance
	if r.HasActiveReplacements() {
		mask |= object.RestrictAccelerators
	}
	return mask
}

// InterceptedCapabilities conditionally exposes an [object.StoredSizeReader]
// that resolves replacement chains before querying r's unwrapped source when
// r's unwrapped source supports stored-size queries.
func (r *Reader) InterceptedCapabilities() []any {
	if r == nil || r.base == nil || !object.SupportsStoredSize(r.base) {
		return nil
	}
	return []any{replaceStoredSizeReader{r: r}}
}

type replaceStoredSizeReader struct {
	r *Reader
}

func (s replaceStoredSizeReader) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	if ctx == nil {
		panic("replace: nil context.Context is misuse")
	}
	if err := object.AdmitLookup(ctx, s.r.format, id); err != nil {
		return 0, err
	}
	selectedID, chain, replaced, err := s.r.mapping.ResolveChain(id)
	if err != nil {
		return 0, err
	}
	if !replaced {
		sz, err := object.StoredSize(ctx, s.r.base, id)
		return sz, object.AttachSourceErrorID(id, err)
	}
	if _, err := s.r.verifyReplacedChain(ctx, id, chain); err != nil {
		return 0, err
	}
	sz, err := object.StoredSize(ctx, s.r.base, selectedID)
	if err != nil {
		return 0, attachReplaceReadError(id, selectedID, err)
	}
	return sz, nil
}

// ResolveStoredEntrySource inspects r's replacement mapping for id so raw
// pack-entry readers reuse stored pack entries only when id is unreplaced,
// while enforcing replacement chain validation and kind/header checks when id
// is replaced.
func (r *Reader) ResolveStoredEntrySource(ctx context.Context, id object.ID) (object.Reader, bool, error) {
	if ctx == nil {
		panic("replace: nil context.Context is misuse")
	}
	if r == nil {
		return nil, false, &object.InvalidIDError{Format: object.FormatUnset}
	}
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, false, err
	}
	_, _, replaced, err := r.mapping.ResolveChain(id)
	if err != nil {
		return nil, false, err
	}
	if !replaced {
		return r.base, true, nil
	}
	obj, err := r.Object(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if _, err := obj.Size(ctx); err != nil {
		return nil, false, err
	}
	return nil, false, nil
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("replace: nil context.Context is misuse")
	}
	return ctx.Err()
}

func (r *Reader) verifyReplacedChain(ctx context.Context, requestedID object.ID, chain []object.ID) (object.Object, error) {
	curObj, err := r.base.Object(ctx, chain[0])
	if err != nil {
		return nil, attachReplaceEdgeError(requestedID, chain[0], chain[1], chain[0], err)
	}
	for i := 0; i < len(chain)-1; i++ {
		origID, nextID := chain[i], chain[i+1]
		nextObj, err := r.base.Object(ctx, nextID)
		if err != nil {
			return nil, attachReplaceEdgeError(requestedID, origID, nextID, nextID, err)
		}
		if curObj.Kind() != nextObj.Kind() {
			return nil, &TypeMismatchError{
				RequestedID:  requestedID,
				OriginalID:   origID,
				TargetID:     nextID,
				OriginalKind: curObj.Kind(),
				TargetKind:   nextObj.Kind(),
			}
		}
		curObj = nextObj
	}
	return curObj, nil
}

// Has reports whether id (or its verified replacement chain in the underlying
// source) is present, failing with [*ChainRefusedError] on cycles/5th edges and
// [*TypeMismatchError] when any traversed replacement edge disagrees on kind.
func (r *Reader) Has(ctx context.Context, id object.ID) (bool, error) {
	if ctx == nil {
		panic("replace: nil context.Context is misuse")
	}
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return false, err
	}
	_, chain, replaced, err := r.mapping.ResolveChain(id)
	if err != nil {
		return false, err
	}
	if !replaced {
		if ch, ok := object.UnwrapAs[object.Checker](r.base); ok {
			present, err := ch.Has(ctx, id)
			return present, object.AttachSourceErrorID(id, err)
		}
		_, err := r.base.Object(ctx, id)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, object.ErrNotFound) {
			return false, nil
		}
		return false, object.AttachSourceErrorID(id, err)
	}
	if _, err := r.verifyReplacedChain(ctx, id, chain); err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Object resolves id through r's captured replacement mapping, verifying equal
// [object.Kind] across every traversed edge in the unwrapped source and
// returning an [object.Object] view backed directly by the selected object
// while retaining requested and selected IDs as provenance.
func (r *Reader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if ctx == nil {
		panic("replace: nil context.Context is misuse")
	}
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, err
	}
	selectedID, chain, replaced, err := r.mapping.ResolveChain(id)
	if err != nil {
		return nil, err
	}
	var selectedObj object.Object
	if !replaced {
		selectedObj, err = r.base.Object(ctx, id)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
	} else {
		selectedObj, err = r.verifyReplacedChain(ctx, id, chain)
		if err != nil {
			return nil, err
		}
	}
	content := object.Content(&replacedContent{
		requestedID: id,
		selectedID:  selectedID,
		selected:    selectedObj,
	})
	lazyObj, err := object.NewLazyObject(id, selectedObj.Kind(), content, r)
	if err != nil {
		return nil, attachReplaceReadError(id, selectedID, err)
	}
	return wrapProvenanceObject(lazyObj, selectedObj, r.base, r, id, selectedID, chain, replaced), nil
}

// ResolvePrefix delegates prefix resolution directly to the unwrapped source
// without inventing held originals from replacement names or hiding targets.
func (r *Reader) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if ctx == nil {
		panic("replace: nil context.Context is misuse")
	}
	if err := object.ValidatePrefix(r.format, hexPrefix); err != nil {
		return object.ID{}, err
	}
	if pr, ok := object.UnwrapAs[object.PrefixResolver](r.base); ok {
		return pr.ResolvePrefix(ctx, hexPrefix)
	}
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	return object.ID{}, &object.CapabilityUnavailableError{
		Capability: "object.PrefixResolver",
		Subject:    "replace.Reader",
	}
}

// Each delegates object enumeration directly to the unwrapped source without
// inventing held originals from replacement names or hiding targets.
func (r *Reader) Each(ctx context.Context, fn func(object.ID) error) error {
	if ctx == nil {
		panic("replace: nil context.Context is misuse")
	}
	if fn == nil {
		panic("replace: nil callback in Each is misuse")
	}
	if sc, ok := object.UnwrapAs[object.Scanner](r.base); ok {
		return sc.Each(ctx, fn)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return &object.CapabilityUnavailableError{
		Capability: "object.Scanner",
		Subject:    "replace.Reader",
	}
}

type replacedContent struct {
	requestedID object.ID
	selectedID  object.ID
	selected    object.Content
}

func (c *replacedContent) Size(ctx context.Context) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	sz, err := c.selected.Size(ctx)
	if err != nil {
		return 0, attachReplaceReadError(c.requestedID, c.selectedID, err)
	}
	return sz, nil
}

func (c *replacedContent) Open(ctx context.Context) (io.ReadCloser, error) {
	rc, _, err := c.OpenSized(ctx)
	return rc, err
}

func (c *replacedContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	if err := checkContext(ctx); err != nil {
		return nil, 0, err
	}
	rc, sz, err := object.OpenContentSized(ctx, c.selected)
	if err != nil {
		return nil, 0, attachReplaceReadError(c.requestedID, c.selectedID, err)
	}
	if c.selectedID == c.requestedID {
		return rc, sz, nil
	}
	return &replacedReadCloser{
		requestedID: c.requestedID,
		selectedID:  c.selectedID,
		rc:          rc,
	}, sz, nil
}

type replacedReadCloser struct {
	requestedID object.ID
	selectedID  object.ID
	rc          io.ReadCloser
}

func (s *replacedReadCloser) Read(p []byte) (int, error) {
	n, err := s.rc.Read(p)
	if err == nil || err == io.EOF {
		return n, err
	}
	return n, attachReplaceReadError(s.requestedID, s.selectedID, err)
}

func (s *replacedReadCloser) Close() error {
	return attachReplaceReadError(s.requestedID, s.selectedID, s.rc.Close())
}

type provenanceMeta struct {
	requestedID object.ID
	selectedID  object.ID
	chain       []object.ID
	replaced    bool
}

func (p provenanceMeta) RequestedID() object.ID        { return p.requestedID }
func (p provenanceMeta) SelectedID() object.ID         { return p.selectedID }
func (p provenanceMeta) Replaced() bool                { return p.replaced }
func (p provenanceMeta) ReplacementChain() []object.ID { return slices.Clone(p.chain) }

type (
	provenanceBlob struct {
		object.Blob
		provenanceMeta
	}
	provenanceTree struct {
		object.Tree
		provenanceMeta
	}
	provenanceCommit struct {
		object.Commit
		provenanceMeta
		selected   object.Object
		sourceBase object.Reader
		reader     object.Reader
	}
	provenanceTag struct {
		object.Tag
		provenanceMeta
	}
	parentOverrideLookup interface {
		LookupParentOverride(id object.ID) ([]object.ID, bool)
	}
	shallowBoundaryLookup interface {
		LookupActiveShallowBoundary(ctx context.Context) ([]object.ID, error)
	}
)

var (
	_ object.Blob                = (*provenanceBlob)(nil)
	_ ProvenanceObject           = (*provenanceBlob)(nil)
	_ object.BoundReaderProvider = (*provenanceBlob)(nil)
	_ object.Tree                = (*provenanceTree)(nil)
	_ ProvenanceObject           = (*provenanceTree)(nil)
	_ object.BoundReaderProvider = (*provenanceTree)(nil)
	_ object.Commit              = (*provenanceCommit)(nil)
	_ ProvenanceObject           = (*provenanceCommit)(nil)
	_ object.BoundReaderProvider = (*provenanceCommit)(nil)
	_ object.Tag                 = (*provenanceTag)(nil)
	_ ProvenanceObject           = (*provenanceTag)(nil)
	_ object.BoundReaderProvider = (*provenanceTag)(nil)
	_ object.SizedOpener         = (*provenanceBlob)(nil)
	_ object.SizedOpener         = (*provenanceTree)(nil)
	_ object.SizedOpener         = (*provenanceCommit)(nil)
	_ object.SizedOpener         = (*provenanceTag)(nil)
)

func (b *provenanceBlob) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	return object.OpenContentSized(ctx, b.Blob)
}
func (t *provenanceTree) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	return object.OpenContentSized(ctx, t.Tree)
}
func (c *provenanceCommit) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	return object.OpenContentSized(ctx, c.Commit)
}
func (t *provenanceTag) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	return object.OpenContentSized(ctx, t.Tag)
}

func wrapProvenanceObject(
	lazyObj object.Object,
	selectedObj object.Object,
	sourceBase object.Reader,
	reader object.Reader,
	requestedID, selectedID object.ID,
	chain []object.ID,
	replaced bool,
) object.Object {
	meta := provenanceMeta{
		requestedID: requestedID,
		selectedID:  selectedID,
		chain:       slices.Clone(chain),
		replaced:    replaced,
	}
	switch lazyObj.Kind() {
	case object.KindTree:
		return &provenanceTree{Tree: lazyObj.(object.Tree), provenanceMeta: meta}
	case object.KindCommit:
		return &provenanceCommit{
			Commit:         lazyObj.(object.Commit),
			provenanceMeta: meta,
			selected:       selectedObj,
			sourceBase:     sourceBase,
			reader:         reader,
		}
	case object.KindTag:
		return &provenanceTag{Tag: lazyObj.(object.Tag), provenanceMeta: meta}
	default:
		return &provenanceBlob{Blob: lazyObj.(object.Blob), provenanceMeta: meta}
	}
}

func (b *provenanceBlob) BoundReader() object.Reader {
	if b == nil {
		return nil
	}
	return object.BoundReader(b.Blob)
}

func (b *provenanceBlob) BindReader(r object.Reader) object.Object {
	if r == nil {
		return b
	}
	return &provenanceBlob{
		Blob:           object.BindReader(b.Blob, r).(object.Blob),
		provenanceMeta: b.provenanceMeta,
	}
}

func (t *provenanceTree) BoundReader() object.Reader {
	if t == nil {
		return nil
	}
	return object.BoundReader(t.Tree)
}

func (t *provenanceTree) BindReader(r object.Reader) object.Object {
	if r == nil {
		return t
	}
	return &provenanceTree{
		Tree:           object.BindReader(t.Tree, r).(object.Tree),
		provenanceMeta: t.provenanceMeta,
	}
}

func (c *provenanceCommit) resolveRequestedParentOverride(ctx context.Context) ([]object.Commit, bool, error) {
	checkTarget := func(target any) ([]object.Commit, bool, error) {
		if pol, ok := target.(parentOverrideLookup); ok {
			if parentIDs, found := pol.LookupParentOverride(c.requestedID); found {
				out := make([]object.Commit, len(parentIDs))
				for i, pid := range parentIDs {
					if !pid.Format().Valid() {
						return nil, true, &object.InvalidIDError{Format: pid.Format()}
					}
					if pid.Format() != c.Format() {
						return nil, true, &object.FormatMismatchError{Expected: c.Format(), Actual: pid.Format(), ID: pid}
					}
					lp, err := object.NewLazyObject(pid, object.KindCommit, nil, c.reader)
					if err != nil {
						return nil, true, attachReplaceReadError(c.requestedID, c.selectedID, err)
					}
					out[i] = lp.(object.Commit)
				}
				return out, true, nil
			}
		}
		if sbl, ok := target.(shallowBoundaryLookup); ok {
			boundary, err := sbl.LookupActiveShallowBoundary(ctx)
			if err != nil {
				return nil, true, attachReplaceReadError(c.requestedID, c.selectedID, err)
			}
			if slices.Contains(boundary, c.requestedID) {
				return []object.Commit{}, true, nil
			}
		}
		return nil, false, nil
	}

	cur := any(c.sourceBase)
	for range 64 {
		if cur == nil {
			break
		}
		if parents, matched, err := checkTarget(cur); matched || err != nil {
			return parents, true, err
		}
		if gci, ok := cur.(object.GuardedCapabilityInterceptor); ok {
			for _, gc := range gci.GuardedInterceptedCapabilities() {
				val, mask := object.UnwrapGuardedCapability(gc)
				if val == nil || mask&object.RestrictAll != 0 {
					continue
				}
				if parents, matched, err := checkTarget(val); matched || err != nil {
					return parents, true, err
				}
			}
		} else if ci, ok := cur.(object.CapabilityInterceptor); ok {
			for _, capVal := range ci.InterceptedCapabilities() {
				val, mask := object.UnwrapGuardedCapability(capVal)
				if val == nil || mask&object.RestrictAll != 0 {
					continue
				}
				if parents, matched, err := checkTarget(val); matched || err != nil {
					return parents, true, err
				}
			}
		}
		if cr, hasRestrictor := cur.(object.CapabilityRestrictor); hasRestrictor {
			if cr.CapabilityRestrictions()&object.RestrictAll != 0 {
				break
			}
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
		break
	}
	return nil, false, nil
}

func (c *provenanceCommit) Parents(ctx context.Context) ([]object.Commit, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if c.replaced {
		if parents, matched, err := c.resolveRequestedParentOverride(ctx); matched || err != nil {
			return parents, err
		}
		parents, err := c.Commit.Parents(ctx)
		if err != nil {
			return nil, attachReplaceReadError(c.requestedID, c.selectedID, err)
		}
		return parents, nil
	}
	if sc, ok := c.selected.(object.Commit); ok {
		baseParents, err := sc.Parents(ctx)
		if err != nil {
			return nil, attachReplaceReadError(c.requestedID, c.selectedID, err)
		}
		out := make([]object.Commit, len(baseParents))
		for i, p := range baseParents {
			lp, err := object.NewLazyObject(p.ID(), object.KindCommit, nil, c.reader)
			if err != nil {
				return nil, attachReplaceReadError(c.requestedID, c.selectedID, err)
			}
			out[i] = lp.(object.Commit)
		}
		return out, nil
	}
	return c.Commit.Parents(ctx)
}

func (c *provenanceCommit) BoundReader() object.Reader {
	if c == nil {
		return nil
	}
	if c.reader != nil {
		return c.reader
	}
	return object.BoundReader(c.Commit)
}

func (c *provenanceCommit) BindReader(r object.Reader) object.Object {
	if r == nil {
		return c
	}
	return &provenanceCommit{
		Commit:         object.BindReader(c.Commit, r).(object.Commit),
		provenanceMeta: c.provenanceMeta,
		selected:       c.selected,
		sourceBase:     c.sourceBase,
		reader:         r,
	}
}

func (t *provenanceTag) BoundReader() object.Reader {
	if t == nil {
		return nil
	}
	return object.BoundReader(t.Tag)
}

func (t *provenanceTag) BindReader(r object.Reader) object.Object {
	if r == nil {
		return t
	}
	return &provenanceTag{
		Tag:            object.BindReader(t.Tag, r).(object.Tag),
		provenanceMeta: t.provenanceMeta,
	}
}
