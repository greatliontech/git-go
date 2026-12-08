// Package namespace provides an opt-in multi-tenant [reference.Store] decorator
// that projects reference names, symbolic targets, prefix scans, reflog
// histories, and reverse object-to-reference lookups into a slash-delimited
// key prefix of a shared backing store.
//
// No store applies namespace projection unless explicitly wrapped via [Wrap].
// Stored symbolic targets under a tenant prefix must remain within that prefix
// with a non-empty wire-valid tenant-relative name; out-of-namespace symbolic
// targets are treated as corrupt on [reference.Reader.Lookup] and symbolic
// dereference, yielded as broken entries on [reference.Scanner.Each], and
// remain removable via unconstrained deletion without dereferencing across
// tenant boundaries. A wrapped store returned by [Wrap] deliberately omits
// [reference.StoreUnwrapper] (reporting scoped regions via
// [reference.StoreRegionReporter] instead) so callers using [reference.UnwrapAs]
// cannot unwrap past tenant confinement to read or mutate sibling namespaces on
// the backing store.
//
// Pure store bricks (such as [github.com/greatliontech/git-go/stores/reference/mem],
// [github.com/greatliontech/git-go/stores/reference/files] with zero Options,
// and [github.com/greatliontech/git-go/stores/reference/reftable]) admit
// arbitrary validated prefixes such as "tenants/acme". When wrapping a
// co-located .git store ([github.com/greatliontech/git-go/gitdir]) configured
// with Git's opt-in refs/* member filter (such as
// [github.com/greatliontech/git-go/policy/refpolicy.IsReferenceMember] via
// [github.com/greatliontech/git-go/config/stores]), use a prefix rooted under
// "refs/" such as Git's native "refs/namespaces/<tenant>".
package namespace

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

const (
	maxValidatorUnwrapSteps = 64
	maxCASRetryAttempts     = 16
)

var errStopProbe = errors.New("namespace: stop broken probe")

// Prefix is an immutable, validated, slash-terminated reference key prefix
// (for example "refs/namespaces/acme/" or "tenants/acme/").
// Its zero value is unset and rejected by [Wrap].
type Prefix struct {
	slash string
}

// NewPrefix validates raw as a non-empty, wire-framed, relative path prefix
// free of leading '/', empty components, ".", and "..", and normalizes it to
// end with a single trailing '/'.
func NewPrefix(raw string) (Prefix, error) {
	if raw == "" {
		return Prefix{}, &reference.InvalidNameError{
			Name:   raw,
			Reason: "empty namespace prefix",
		}
	}
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case 0, '\n', '\r':
			return Prefix{}, &reference.InvalidNameError{
				Name:   raw,
				Reason: "namespace prefix contains NUL, LF, or CR",
			}
		}
	}
	if raw[0] == '/' {
		return Prefix{}, &reference.InvalidNameError{
			Name:   raw,
			Reason: "namespace prefix begins with '/'",
		}
	}
	trimmed := strings.TrimSuffix(raw, "/")
	start := 0
	for i := 0; i <= len(trimmed); i++ {
		if i == len(trimmed) || trimmed[i] == '/' {
			switch trimmed[start:i] {
			case "":
				return Prefix{}, &reference.InvalidNameError{
					Name:   raw,
					Reason: "namespace prefix contains empty path component",
				}
			case ".", "..":
				return Prefix{}, &reference.InvalidNameError{
					Name:   raw,
					Reason: "namespace prefix contains '.' or '..' component",
				}
			}
			start = i + 1
		}
	}
	return Prefix{slash: trimmed + "/"}, nil
}

// MustNewPrefix is like [NewPrefix] but panics if raw is invalid.
func MustNewPrefix(raw string) Prefix {
	p, err := NewPrefix(raw)
	if err != nil {
		panic(err)
	}
	return p
}

// String returns the normalized slash-terminated prefix string, or "" when p is zero.
func (p Prefix) String() string { return p.slash }

// IsZero reports whether p is the zero-value Prefix.
func (p Prefix) IsZero() bool { return p.slash == "" }

type namespaceIdentity struct {
	base   reference.StoreID
	prefix string
}

type namespacedStore struct {
	origBase   reference.Store
	rawBase    reference.Store
	prefix     Prefix
	v          reference.Validator
	fallbackID reference.StoreID
	caps       []any
}

var (
	_ reference.Store                 = (*namespacedStore)(nil)
	_ reference.ValidatorReporter     = (*namespacedStore)(nil)
	_ reference.ValidatorBindable     = (*namespacedStore)(nil)
	_ reference.RawViewProvider       = (*namespacedStore)(nil)
	_ reference.StoreIdentityReporter = (*namespacedStore)(nil)
	_ reference.StoreRegionReporter   = (*namespacedStore)(nil)
	_ reference.SlotIdentityResolver  = (*namespacedStore)(nil)
	_ reference.CapabilityInterceptor = (*namespacedStore)(nil)
)

// Wrap decorates store so all operations are isolated to prefix.
// Wrap panics if store is nil or prefix is zero.
//
// Any [reference.Validator] bound to store is detached when delegating to the
// backing store so tenant-relative root names (such as "HEAD" mapped to
// "<prefix>HEAD") are governed solely by validators attached to the returned
// namespaced store in tenant coordinate space. Wrapping an already-namespaced
// store flattens both prefixes into a single combined namespace.
func Wrap(store reference.Store, prefix Prefix) reference.Store {
	if store == nil {
		panic("namespace: nil reference.Store in Wrap is misuse")
	}
	if prefix.IsZero() {
		panic("namespace: zero Prefix in Wrap is misuse")
	}
	if inner, ok := store.(*namespacedStore); ok {
		return newNamespacedStore(
			inner.origBase,
			inner.rawBase,
			Prefix{slash: inner.prefix.slash + prefix.slash},
			nil,
			inner.fallbackID,
		)
	}
	rawBase := stripValidators(store)
	return newNamespacedStore(store, rawBase, prefix, nil, reference.NewStoreID())
}

func newNamespacedStore(
	origBase, rawBase reference.Store,
	prefix Prefix,
	v reference.Validator,
	fallbackID reference.StoreID,
) *namespacedStore {
	ns := &namespacedStore{
		origBase:   origBase,
		rawBase:    rawBase,
		prefix:     prefix,
		v:          v,
		fallbackID: fallbackID,
	}
	ns.caps = buildCapabilities(ns)
	return ns
}

func stripValidators(s reference.Store) reference.Store {
	cur := s
	for range maxValidatorUnwrapSteps {
		if reference.ValidatorOf(cur) == nil {
			break
		}
		vb, ok := cur.(reference.ValidatorBindable)
		if !ok {
			break
		}
		next := vb.WithValidator(nil)
		if next == nil {
			break
		}
		cur = next
	}
	return cur
}

func (ns *namespacedStore) Format() object.Format {
	return ns.rawBase.Format()
}

func (ns *namespacedStore) Validator() reference.Validator {
	return ns.v
}

func (ns *namespacedStore) WithValidator(v reference.Validator) reference.Store {
	return newNamespacedStore(ns.origBase, ns.rawBase, ns.prefix, reference.NormalizeValidator(v), ns.fallbackID)
}

func unwrapSingleRawView(s reference.Store) reference.Store {
	cur := s
	for range maxValidatorUnwrapSteps {
		if rv, ok := cur.(reference.RawViewProvider); ok {
			if r := rv.RawStore(); r != nil {
				return stripValidators(r)
			}
			break
		}
		u, ok := cur.(reference.StoreUnwrapper)
		if !ok {
			break
		}
		next := u.UnwrapStore()
		if next == nil {
			break
		}
		cur = next
	}
	return nil
}

func (ns *namespacedStore) RawStore() reference.Store {
	rawTarget := ns.rawBase
	if r := unwrapSingleRawView(ns.origBase); r != nil {
		rawTarget = r
	}
	return newNamespacedStore(ns.origBase, rawTarget, ns.prefix, nil, ns.fallbackID)
}

func (ns *namespacedStore) StoreIdentity() reference.StoreID {
	regs := ns.StoreRegions()
	return reference.StoreIDFrom(namespaceIdentity{
		base:   regs[0].Store,
		prefix: regs[0].Prefix,
	})
}

func (ns *namespacedStore) StoreRegions() []reference.StoreRegion {
	baseRegs := reference.CollectStoreRegions(ns.origBase)
	if len(baseRegs) == 0 {
		return []reference.StoreRegion{{
			Store:  ns.fallbackID,
			Prefix: ns.prefix.slash,
		}}
	}
	out := make([]reference.StoreRegion, len(baseRegs))
	for i, r := range baseRegs {
		tok := r.Store
		if !tok.IsSet() {
			tok = ns.fallbackID
		}
		out[i] = reference.StoreRegion{
			Store:  tok,
			Prefix: r.Prefix + ns.prefix.slash,
		}
	}
	return out
}

func (ns *namespacedStore) ResolveSlotIdentity(rawName string) reference.SlotIdentity {
	qual := ns.prefix.slash + rawName
	slot := reference.ResolveSlotIdentity(ns.origBase, qual)
	if !slot.Store.IsSet() {
		return reference.SlotIdentity{
			Store:    ns.fallbackID,
			FullName: qual,
		}
	}
	return slot
}

func (ns *namespacedStore) InterceptedCapabilities() []any {
	return ns.caps
}

func (ns *namespacedStore) prefixRaw(rel string) reference.Name {
	return reference.RawName(ns.prefix.slash + rel)
}

func (ns *namespacedStore) stripPrefixRaw(full string) (string, bool) {
	if !strings.HasPrefix(full, ns.prefix.slash) {
		return "", false
	}
	return full[len(ns.prefix.slash):], true
}

func (ns *namespacedStore) stripValidName(full string) (reference.Name, bool) {
	rel, ok := ns.stripPrefixRaw(full)
	if !ok {
		return reference.Name{}, false
	}
	n, err := reference.NewName(rel)
	if err != nil {
		return reference.Name{}, false
	}
	return n, true
}

func (ns *namespacedStore) tenantProperties() reference.StoreProperties {
	p, ok := reference.PropertiesOf(ns.rawBase)
	if !ok {
		return reference.StoreProperties{}
	}
	return p
}

func buildCapabilities(ns *namespacedStore) []any {
	var caps []any
	if _, hasPR := reference.UnwrapAs[reference.PropertyReporter](ns.rawBase); hasPR {
		caps = append(caps, namespacedPropertyReporter{ns: ns})
	}
	caps = appendHistoryCapabilities(caps, ns)
	if oi, hasOI := reference.UnwrapAs[reference.ObjectIndexReader](ns.rawBase); hasOI {
		caps = append(caps, namespacedObjectIndexReader{ns: ns, oi: oi})
	}
	if ps, hasPS := reference.UnwrapAs[reference.PeeledScanner](ns.rawBase); hasPS {
		caps = append(caps, namespacedPeeledScanner{ns: ns, ps: ps})
	}
	return caps
}

type namespacedPropertyReporter struct {
	ns *namespacedStore
}

func (p namespacedPropertyReporter) Properties() reference.StoreProperties {
	return p.ns.tenantProperties()
}

type namespacedObjectIndexReader struct {
	ns *namespacedStore
	oi reference.ObjectIndexReader
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("namespace: nil context.Context is misuse")
	}
	return ctx.Err()
}

func (a namespacedObjectIndexReader) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	if ctx == nil {
		panic("namespace: nil context.Context in RefsForObject is misuse")
	}
	if err := object.AdmitLookup(ctx, a.ns.Format(), id); err != nil {
		return nil, err
	}
	names, err := a.oi.RefsForObject(ctx, id)
	if err != nil {
		return nil, a.ns.scrubError(err)
	}
	var out []reference.Name
	for _, full := range names {
		relName, ok := a.ns.stripValidName(full.String())
		if !ok {
			continue
		}
		if !reference.IncludeInScan(a.ns.v, relName.String()) {
			continue
		}
		if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, relName, a.ns.v); vErr != nil {
			if errors.Is(vErr, reference.ErrInvalidName) {
				continue
			}
			return nil, vErr
		}
		out = append(out, relName)
	}
	return out, nil
}

func (ns *namespacedStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("namespace: nil context.Context in Lookup is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, name, ns.v); err != nil {
		return reference.Value{}, err
	}
	if err := checkContext(ctx); err != nil {
		return reference.Value{}, err
	}
	val, err := ns.rawBase.Lookup(ctx, ns.prefixRaw(name.String()))
	if err != nil {
		return reference.Value{}, ns.scrubError(err)
	}
	if val.IsSymbolic() {
		relTarget, ok := ns.stripValidName(val.Target().String())
		if !ok {
			return reference.Value{}, &reference.CorruptError{
				Location: name.String(),
				Detail:   "symbolic target outside namespace",
			}
		}
		if err := reference.ValidateStoredSymbolicTarget(ctx, name, relTarget.String(), ns.v); err != nil {
			return reference.Value{}, err
		}
		return reference.MustSymbolic(relTarget), nil
	}
	return val, nil
}

type namespacedPeeledScanner struct {
	ns *namespacedStore
	ps reference.PeeledScanner
}

func (a namespacedPeeledScanner) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("namespace: nil context.Context in EachPeeled is misuse")
	}
	if fn == nil {
		panic("namespace: nil callback in EachPeeled is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	return a.ns.scanInternal(ctx, prefix, a.ps.EachPeeled, fn)
}

func (ns *namespacedStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("namespace: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("namespace: nil callback in Each is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	return ns.eachInternal(ctx, prefix, fn)
}

func (ns *namespacedStore) eachInternal(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return ns.scanInternal(ctx, prefix, ns.rawBase.Each, fn)
}

func (ns *namespacedStore) scanInternal(
	ctx context.Context,
	prefix string,
	rawScan func(context.Context, string, func(reference.Ref) error) error,
	fn func(reference.Ref) error,
) error {
	err := rawScan(ctx, ns.prefix.slash+prefix, func(r reference.Ref) error {
		rel, inNS := ns.stripPrefixRaw(r.Name)
		if !inNS || !strings.HasPrefix(rel, prefix) {
			return nil
		}
		nObj, nErr := reference.NewName(rel)
		if nErr != nil {
			detail := ns.scrubString(r.BrokenDetail)
			if detail == "" {
				detail = nErr.Error()
			}
			return fn(reference.Ref{
				Name:         rel,
				Broken:       true,
				BrokenDetail: detail,
				RawBytes:     slices.Clone(r.RawBytes),
			})
		}
		if !r.Broken && !reference.IncludeInScan(ns.v, rel) {
			return nil
		}
		if vErr := reference.ValidateName(ctx, reference.ValidateOpLookup, nObj, ns.v); vErr != nil {
			if !errors.Is(vErr, reference.ErrInvalidName) {
				return vErr
			}
			detail := ns.scrubString(r.BrokenDetail)
			if detail == "" {
				detail = vErr.Error()
			}
			return fn(reference.Ref{
				Name:         rel,
				Broken:       true,
				BrokenDetail: detail,
				RawBytes:     slices.Clone(r.RawBytes),
			})
		}
		if r.Broken {
			return fn(reference.Ref{
				Name:         rel,
				ValidName:    nObj,
				Broken:       true,
				BrokenDetail: ns.scrubString(r.BrokenDetail),
				RawBytes:     slices.Clone(r.RawBytes),
			})
		}
		val := r.Value
		if val.IsSymbolic() {
			relTarget, ok := ns.stripValidName(val.Target().String())
			if !ok {
				return fn(reference.Ref{
					Name:         rel,
					ValidName:    nObj,
					Broken:       true,
					BrokenDetail: "symbolic target outside namespace",
				})
			}
			if cErr := reference.ValidateStoredSymbolicTarget(ctx, nObj, relTarget.String(), ns.v); cErr != nil {
				if !errors.Is(cErr, reference.ErrCorrupt) {
					return cErr
				}
				return fn(reference.Ref{
					Name:         rel,
					ValidName:    nObj,
					Broken:       true,
					BrokenDetail: cErr.Error(),
					RawBytes:     []byte(relTarget.String()),
				})
			}
			val = reference.MustSymbolic(relTarget)
		}
		return fn(reference.Ref{
			Name:          rel,
			ValidName:     nObj,
			Value:         val,
			PeelCertified: r.PeelCertified && val.IsDirect(),
		})
	})
	if err != nil {
		return ns.scrubError(err)
	}
	return nil
}

func (ns *namespacedStore) isBrokenStored(probeCtx context.Context, raw string) (bool, error) {
	foundBroken := false
	err := ns.eachInternal(probeCtx, raw, func(r reference.Ref) error {
		if r.Name == raw {
			foundBroken = r.Broken
			return errStopProbe
		}
		if r.Name > raw {
			return errStopProbe
		}
		return nil
	})
	if err != nil && !errors.Is(err, errStopProbe) {
		return false, err
	}
	return foundBroken, nil
}

type namespaceBackingValidator struct {
	ns *namespacedStore
}

func (bv *namespaceBackingValidator) ProfileName() string {
	if pr, ok := bv.ns.v.(reference.ValidationProfileReporter); ok {
		return pr.ProfileName()
	}
	return ""
}

func (bv *namespaceBackingValidator) CompareResolvedOnNoDeref() bool {
	if nr, ok := bv.ns.v.(reference.NoDerefResolvedExpectationer); ok {
		return nr.CompareResolvedOnNoDeref()
	}
	return false
}

func (bv *namespaceBackingValidator) AdmitsNonMemberOperands() bool {
	return reference.AdmitsNonMemberOperands(bv.ns.v)
}

func (bv *namespaceBackingValidator) IncludeInScan(raw string) bool {
	rel, inNS := bv.ns.stripPrefixRaw(raw)
	if !inNS {
		return true
	}
	if _, err := reference.NewName(rel); err != nil {
		return true
	}
	return reference.IncludeInScan(bv.ns.v, rel)
}

func (bv *namespaceBackingValidator) IsNonReferenceMetadata(raw string) bool {
	rel, inNS := bv.ns.stripPrefixRaw(raw)
	if !inNS {
		return false
	}
	return reference.IsNonReferenceMetadata(bv.ns.v, rel)
}

func (bv *namespaceBackingValidator) Validate(ctx context.Context, req reference.ValidationRequest) error {
	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpHistory:
		rel, inNS := bv.ns.stripPrefixRaw(req.OriginalName.String())
		if !inNS {
			return nil
		}
		nObj, err := reference.NewName(rel)
		if err != nil {
			return err
		}
		if bv.ns.v == nil {
			return nil
		}
		return bv.ns.v.Validate(ctx, reference.ValidationRequest{
			Op:           req.Op,
			OriginalName: nObj,
		})

	case reference.ValidateOpStoredTarget:
		relOrig, inNS := bv.ns.stripPrefixRaw(req.OriginalName.String())
		if !inNS {
			return nil
		}
		relTarget, ok := bv.ns.stripValidName(req.StoredTarget)
		if !ok {
			return &reference.CorruptError{
				Location: relOrig,
				Detail:   "symbolic target outside namespace",
			}
		}
		if bv.ns.v == nil {
			return nil
		}
		return bv.ns.v.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpStoredTarget,
			OriginalName: reference.RawName(relOrig),
			StoredTarget: relTarget.String(),
		})

	case reference.ValidateOpUpdateOperand:
		relOrig, inNS := bv.ns.stripPrefixRaw(req.OriginalName.String())
		if !inNS {
			return &reference.InvalidNameError{
				Name:   req.OriginalName.String(),
				Reason: "operand outside namespace",
			}
		}
		nObj, err := reference.NewName(relOrig)
		if err != nil {
			return err
		}
		if bv.ns.v == nil {
			return nil
		}
		return bv.ns.v.Validate(ctx, reference.ValidationRequest{
			Op:              reference.ValidateOpUpdateOperand,
			OriginalName:    nObj,
			Old:             bv.ns.unprefixExpectation(req.Old),
			New:             bv.ns.unprefixNewState(req.New),
			NoDeref:         req.NoDeref,
			SkipObjectCheck: req.SkipObjectCheck,
		})

	case reference.ValidateOpUpdateTarget:
		relOrig, inNS := bv.ns.stripPrefixRaw(req.OriginalName.String())
		if !inNS {
			return &reference.InvalidNameError{
				Name:   req.OriginalName.String(),
				Reason: "operand outside namespace",
			}
		}
		origName, origErr := reference.NewName(relOrig)
		var relTarget reference.Name
		if !req.TargetName.IsZero() && req.TargetName != req.OriginalName {
			var ok bool
			relTarget, ok = bv.ns.stripValidName(req.TargetName.String())
			if !ok {
				return &reference.CorruptError{
					Location: relOrig,
					Detail:   "symbolic target outside namespace",
				}
			}
		}
		if origErr != nil {
			return origErr
		}
		if !req.TargetName.IsZero() && req.TargetName == req.OriginalName {
			relTarget = origName
		}
		if bv.ns.v == nil {
			return nil
		}
		return bv.ns.v.Validate(ctx, reference.ValidationRequest{
			Op:              reference.ValidateOpUpdateTarget,
			OriginalName:    origName,
			TargetName:      relTarget,
			Old:             bv.ns.unprefixExpectation(req.Old),
			New:             bv.ns.unprefixNewState(req.New),
			NoDeref:         req.NoDeref,
			SkipObjectCheck: req.SkipObjectCheck,
		})

	default:
		return nil
	}
}
