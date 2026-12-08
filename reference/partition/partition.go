// Package partition provides a store-agnostic reference router that partitions
// a reference namespace into private and shared [reference.Store] instances.
//
// In Git worktree layouts, per-worktree references (such as HEAD,
// refs/bisect/*, and refs/worktree/*) live in a private store while repository-wide
// references (such as refs/heads/* and refs/tags/*) live in a shared common store.
// [Store] routes reads, scans, batches, and optional [reflog] operations across
// any two [reference.Store] implementations according to an explicit
// [Options.PrivateNames] matcher.
//
// [Store] exposes [reference.PropertyReporter] conditionally via
// [Store.InterceptedCapabilities] (only when its underlying stores report
// properties or an explicit override is configured) to compute conservative
// cross-partition guarantees—downgrading two [reference.AtomicWholeStore]
// stacks to [reference.AtomicPerStack] and propagating refused transitions such
// as [reference.TransitionCrossStackSwap]—rather than leaking a single child
// store's whole-store atomicity claim across a two-store boundary.
package partition

import (
	"cmp"
	"context"
	"reflect"
	"slices"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// Provider is implemented by partitioned reference stores that route private
// and shared reference names across two underlying stores.
type Provider interface {
	Partitions() (private, shared reference.Store)
}

// PhysicalViewSpec describes the physical stores and path-qualification rules
// of a multi-partition reference view for physical layout verification.
type PhysicalViewSpec struct {
	Private           reference.Store
	Shared            reference.Store
	IsPrivateRaw      func(string) bool
	QualifyPrivate    func(string) string
	PrivateStackLabel string
	SharedUnexamined  string
}

// PhysicalViewProvider is optionally implemented by partitioned layout stores
// that expose explicit private and shared physical inspection metadata.
type PhysicalViewProvider interface {
	PhysicalViewSpec() PhysicalViewSpec
}

// PeerCoordinator is optionally implemented by homogeneous reference.Store
// bricks (discovered via [reference.UnwrapAs]) that coordinate native
// two-partition lock-ordered overlay batches, reflog transfers, and peer
// handle linking across validator and raw views.
type PeerCoordinator interface {
	BindPeers(private, shared reference.Store, isPrivateRaw func(string) bool) (boundPrivate, boundShared reference.Store, ok bool)
	OverlayBatch(ctx context.Context, private, shared reference.Store, isPrivateRaw func(string) bool, validator reference.Validator, batch reference.Batch) (reference.BatchResult, error)
	OverlayBatchWithLog(ctx context.Context, private, shared reference.Store, isPrivateRaw func(string) bool, validator reference.Validator, batch reflog.Batch) (reflog.BatchResult, error)
	OverlayTransfer(ctx context.Context, private, shared reference.Store, isPrivateRaw func(string) bool, props reflog.Properties, req reflog.TransferRequest) (reflog.Result, error)
}

// BatchHook executes a coordinated [reference.Batch] across private and shared
// stores when a layout-specific multi-store fast path is configured.
type BatchHook func(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	validator reference.Validator,
	batch reference.Batch,
) (reference.BatchResult, error)

// BatchLogHook executes a coordinated [reflog.Batch] across private and shared
// stores when a layout-specific multi-store fast path is configured.
type BatchLogHook func(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	validator reference.Validator,
	batch reflog.Batch,
) (reflog.BatchResult, error)

// TransferHook executes a coordinated [reflog.TransferRequest] across private
// and shared stores when a layout-specific multi-store fast path is configured.
type TransferHook func(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	req reflog.TransferRequest,
) (reflog.Result, error)

// Options configures a partitioned [Store].
type Options struct {
	// Private is the optional private partition store (e.g. a linked-worktree
	// store). When nil, all references route to the shared store passed to [New].
	Private reference.Store
	// PrivateNames selects which raw reference names route to Private when
	// Private is non-nil. Required when Private is non-nil.
	PrivateNames pattern.Matcher
	// Validator is the optional reference policy validator applied by the view.
	Validator reference.Validator
	// Properties overrides the reported StoreProperties when set.
	Properties opt.Val[reference.StoreProperties]
	// ReflogProperties overrides the reported reflog.Properties when set.
	ReflogProperties opt.Val[reflog.Properties]
	// StoreIdentity overrides StoreIdentity() when set.
	StoreIdentity reference.StoreID
	// Regions overrides StoreRegions() when non-empty.
	Regions []reference.StoreRegion
	// BatchHook optionally supplies a layout-specific cross-partition batch executor.
	BatchHook BatchHook
	// BatchLogHook optionally supplies a layout-specific cross-partition reflog batch executor.
	BatchLogHook BatchLogHook
	// TransferHook optionally supplies a layout-specific cross-partition transfer executor.
	TransferHook TransferHook
	// QualifyPrivate optionally qualifies raw reference names from Private in
	// [Store.PhysicalViewSpec].
	QualifyPrivate func(string) string
	// PrivateStackLabel optionally labels Private's physical storage location in
	// [Store.PhysicalViewSpec].
	PrivateStackLabel string
	// SharedUnexamined optionally labels Shared in [Store.PhysicalViewSpec] when
	// verification halts on Private (defaults to "<shared>" when partitioned and empty).
	SharedUnexamined string
}

// DefaultOptions returns standard [Options].
func DefaultOptions() Options {
	return Options{}
}

// Store routes reference operations across a private and a shared [reference.Store].
type Store struct {
	private           reference.Store
	shared            reference.Store
	privateNames      pattern.Matcher
	validator         reference.Validator
	propsOverride     *reference.StoreProperties
	logPropsOverride  *reflog.Properties
	identity          reference.StoreID
	privFallbackID    reference.StoreID
	sharedFallbackID  reference.StoreID
	regions           []reference.StoreRegion
	batchHook         BatchHook
	batchLogHook      BatchLogHook
	transferHook      TransferHook
	qualifyPrivate    func(string) string
	privateStackLabel string
	sharedUnexamined  string
	peerCoord         PeerCoordinator
}

type partitionIdentity struct {
	privID   reference.StoreID
	sharedID reference.StoreID
}

var (
	_ reference.Store                 = (*Store)(nil)
	_ Provider                        = (*Store)(nil)
	_ PhysicalViewProvider            = (*Store)(nil)
	_ reference.StoreIdentityReporter = (*Store)(nil)
	_ reference.StoreRegionReporter   = (*Store)(nil)
	_ reference.SlotIdentityResolver  = (*Store)(nil)
	_ reference.ValidatorReporter     = (*Store)(nil)
	_ reference.ValidatorBindable     = (*Store)(nil)
	_ reference.RawViewProvider       = (*Store)(nil)
	_ reference.CapabilityInterceptor = (*Store)(nil)
)

func normPatternMatcher(m pattern.Matcher) pattern.Matcher {
	if fn, ok := m.(pattern.Func); ok && fn == nil {
		return nil
	}
	return m
}

// New constructs a partitioned [Store] over shared and opts. It panics if
// shared is nil.
func New(shared reference.Store, opts Options) *Store {
	opts.PrivateNames = normPatternMatcher(opts.PrivateNames)
	opts.Validator = reference.NormalizeValidator(opts.Validator)
	if shared == nil {
		panic("reference/partition: nil shared store in New is misuse")
	}
	var privFallbackID reference.StoreID
	if opts.Private != nil {
		if opts.PrivateNames == nil {
			panic("reference/partition: nil PrivateNames with non-nil Private store in New is misuse")
		}
		if opts.Private.Format() != shared.Format() {
			panic("reference/partition: mismatched Private and Shared object formats in New is misuse")
		}
		privFallbackID = reference.NewStoreID()
	}
	s := &Store{
		private:           opts.Private,
		shared:            shared,
		privateNames:      opts.PrivateNames,
		validator:         opts.Validator,
		propsOverride:     cloneStorePropertiesOverride(opts.Properties),
		logPropsOverride:  cloneReflogPropertiesVal(opts.ReflogProperties),
		identity:          opts.StoreIdentity,
		privFallbackID:    privFallbackID,
		sharedFallbackID:  reference.NewStoreID(),
		regions:           slices.Clone(opts.Regions),
		batchHook:         opts.BatchHook,
		batchLogHook:      opts.BatchLogHook,
		transferHook:      opts.TransferHook,
		qualifyPrivate:    opts.QualifyPrivate,
		privateStackLabel: opts.PrivateStackLabel,
		sharedUnexamined:  opts.SharedUnexamined,
	}
	if s.validator != nil {
		s.shared = bindValidator(s.shared, s.validator)
		if s.private != nil {
			s.private = bindValidator(s.private, s.validator)
		}
	}
	if s.private != nil {
		if pc, ok := reference.UnwrapAs[PeerCoordinator](s.shared); ok {
			if bp, bs, paired := pc.BindPeers(s.private, s.shared, s.IsPrivateRaw); paired {
				s.private = bp
				s.shared = bs
				s.peerCoord = pc
			}
		}
	}
	return s
}

func isValidatorBindable(st reference.Store) bool {
	if st == nil {
		return false
	}
	_, ok := st.(reference.ValidatorBindable)
	return ok
}

func (s *Store) needsOwnValidation(target reference.Store) bool {
	return s.validator != nil && target != nil && !isValidatorBindable(target)
}

func bindValidator(st reference.Store, v reference.Validator) reference.Store {
	if st == nil {
		return nil
	}
	if vb, ok := st.(reference.ValidatorBindable); ok {
		return vb.WithValidator(v)
	}
	return st
}

// Partitions returns the private and shared stores underlying s.
// When s has no private partition, private is nil.
func (s *Store) Partitions() (private, shared reference.Store) {
	return s.private, s.shared
}

// PrivateNames returns the private-name matcher configured on s, or nil.
func (s *Store) PrivateNames() pattern.Matcher {
	return s.privateNames
}

// PhysicalViewSpec describes the physical stores and path-qualification rules
// backing s, implementing [PhysicalViewProvider].
func (s *Store) PhysicalViewSpec() PhysicalViewSpec {
	if s.private == nil {
		return PhysicalViewSpec{
			Shared:           s.shared,
			SharedUnexamined: s.sharedUnexamined,
		}
	}
	return PhysicalViewSpec{
		Private:           s.private,
		Shared:            s.shared,
		IsPrivateRaw:      s.IsPrivateRaw,
		QualifyPrivate:    s.qualifyPrivate,
		PrivateStackLabel: s.privateStackLabel,
		SharedUnexamined:  cmp.Or(s.sharedUnexamined, "<shared>"),
	}
}

// IsPrivate reports whether name routes to the private partition.
func (s *Store) IsPrivate(name reference.Name) bool {
	return s.IsPrivateRaw(name.String())
}

// IsPrivateRaw reports whether raw routes to the private partition.
func (s *Store) IsPrivateRaw(raw string) bool {
	return s.private != nil && s.privateNames != nil && s.privateNames.Match(raw)
}

// Format returns the object hash format of the partitioned store.
func (s *Store) Format() object.Format {
	return s.shared.Format()
}

// Validator returns the active [reference.Validator] on s, or nil.
func (s *Store) Validator() reference.Validator {
	return s.validator
}

// WithValidator returns a shallow copy of s bound to v.
func (s *Store) WithValidator(v reference.Validator) reference.Store {
	return s.BindValidator(v)
}

// BindValidator returns a typed shallow copy of s bound to v.
func (s *Store) BindValidator(v reference.Validator) *Store {
	v = reference.NormalizeValidator(v)
	cp := *s
	cp.validator = v
	cp.shared = bindValidator(s.shared, v)
	if s.private != nil {
		cp.private = bindValidator(s.private, v)
	}
	if cp.peerCoord != nil && cp.private != nil {
		if bp, bs, paired := cp.peerCoord.BindPeers(cp.private, cp.shared, cp.IsPrivateRaw); paired {
			cp.private = bp
			cp.shared = bs
		}
	}
	return &cp
}

// RawStore returns a raw view of s that bypasses validator name/scan filtering.
func (s *Store) RawStore() reference.Store {
	cp := *s
	cp.validator = nil
	cp.shared = reference.RawView(s.shared)
	if s.private != nil {
		cp.private = reference.RawView(s.private)
	}
	if cp.peerCoord != nil && cp.private != nil {
		if bp, bs, paired := cp.peerCoord.BindPeers(cp.private, cp.shared, cp.IsPrivateRaw); paired {
			cp.private = bp
			cp.shared = bs
		}
	}
	return &cp
}

// StoreIdentity returns an identity token representing s's partition pair.
func (s *Store) StoreIdentity() reference.StoreID {
	if s.identity.IsSet() {
		return s.identity
	}
	sharedID := storeIdentityOf(s.shared)
	if !sharedID.IsSet() {
		sharedID = s.sharedFallbackID
	}
	if s.private == nil {
		return sharedID
	}
	privID := storeIdentityOf(s.private)
	if !privID.IsSet() {
		privID = s.privFallbackID
	}
	return reference.StoreIDFrom(partitionIdentity{
		privID:   privID,
		sharedID: sharedID,
	})
}

func storeIdentityOf(st reference.Store) reference.StoreID {
	if st == nil {
		return reference.StoreID{}
	}
	if regs := reference.CollectStoreRegions(st); len(regs) == 1 && regs[0].Prefix == "" && regs[0].Store.IsSet() {
		return regs[0].Store
	}
	if ir, ok := reference.UnwrapAs[reference.StoreIdentityReporter](st); ok {
		return ir.StoreIdentity()
	}
	return reference.ResolveSlotIdentity(st, "").Store
}

func appendChildRegions(out []reference.StoreRegion, child reference.Store, fallbackID reference.StoreID) []reference.StoreRegion {
	if child == nil {
		return out
	}
	regs := reference.CollectStoreRegions(child)
	if len(regs) == 0 {
		if fallbackID.IsSet() {
			out = append(out, reference.StoreRegion{Store: fallbackID})
		}
		return out
	}
	for _, r := range regs {
		if !r.Store.IsSet() {
			r.Store = fallbackID
		}
		if r.Store.IsSet() {
			out = append(out, r)
		}
	}
	return out
}

// StoreRegions returns the distinct physical storage regions backing s.
func (s *Store) StoreRegions() []reference.StoreRegion {
	if len(s.regions) > 0 {
		return slices.Clone(s.regions)
	}
	var out []reference.StoreRegion
	if s.identity.IsSet() {
		out = append(out, reference.StoreRegion{Store: s.identity})
	}
	if s.private != nil {
		out = appendChildRegions(out, s.private, s.privFallbackID)
	}
	out = appendChildRegions(out, s.shared, s.sharedFallbackID)
	return out
}

// ResolveSlotIdentity resolves rawName to the backing slot in s's private or
// shared partition according to [Store.IsPrivateRaw].
func (s *Store) ResolveSlotIdentity(rawName string) reference.SlotIdentity {
	if s == nil {
		return reference.SlotIdentity{FullName: rawName}
	}
	if s.IsPrivateRaw(rawName) {
		slot := reference.ResolveSlotIdentity(s.private, rawName)
		if !slot.Store.IsSet() {
			slot.Store = s.privFallbackID
		}
		return slot
	}
	slot := reference.ResolveSlotIdentity(s.shared, rawName)
	if !slot.Store.IsSet() {
		slot.Store = s.sharedFallbackID
	}
	return slot
}

func cloneStorePropertiesOverride(in opt.Val[reference.StoreProperties]) *reference.StoreProperties {
	cp, ok := in.Get()
	if !ok {
		return nil
	}
	cp.RefusedTransitions = slices.Clone(cp.RefusedTransitions)
	return &cp
}

func cloneStorePropertiesPtr(in *reference.StoreProperties) *reference.StoreProperties {
	if in == nil {
		return nil
	}
	cp := *in
	cp.RefusedTransitions = slices.Clone(in.RefusedTransitions)
	return &cp
}

func cloneReflogPropertiesVal(in opt.Val[reflog.Properties]) *reflog.Properties {
	v, ok := in.Get()
	if !ok {
		return nil
	}
	return &v
}

func cloneReflogPropertiesPtr(in *reflog.Properties) *reflog.Properties {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

// CombineNamePredicates returns the logical OR of a and b, returning the
// non-nil predicate directly when the other is nil (or nil when both are nil).
func CombineNamePredicates(a, b func(reference.Name) bool) func(reference.Name) bool {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return func(n reference.Name) bool {
		return a(n) || b(n)
	}
}

// OverlayTransferRoute holds the resolved private and shared brick owners for a
// partitioned [reflog.TransferRequest].
type OverlayTransferRoute[S any] struct {
	SourceOwner S
	DestOwner   S
	SymrefOwner S
	OtherView   S
}

// RouteOverlayTransfer resolves the source, destination, retargeted-symref, and
// opposite-partition brick owners for req across privBrick and sharedBrick.
func RouteOverlayTransfer[S any](
	privBrick, sharedBrick S,
	isPrivateRaw func(string) bool,
	props reflog.Properties,
	req reflog.TransferRequest,
) OverlayTransferRoute[S] {
	srcPriv := isPrivateRaw != nil && isPrivateRaw(req.Source.String())
	dstPriv := isPrivateRaw != nil && isPrivateRaw(req.Destination.String())
	effRetarget, hasRetarget := reflog.EffectiveRetargetSymref(req, props)
	retargetPriv := hasRetarget && isPrivateRaw != nil && isPrivateRaw(effRetarget.String())

	srcOwner := sharedBrick
	if srcPriv {
		srcOwner = privBrick
	}
	dstOwner := sharedBrick
	if dstPriv {
		dstOwner = privBrick
	}
	symOwner := sharedBrick
	if retargetPriv {
		symOwner = privBrick
	}
	sameOwner := srcPriv == dstPriv
	if !sameOwner {
		srcAny := any(srcOwner)
		dstAny := any(dstOwner)
		if reflect.ValueOf(srcAny).IsValid() && reflect.ValueOf(dstAny).IsValid() &&
			reflect.ValueOf(srcAny).Comparable() && reflect.ValueOf(dstAny).Comparable() {
			sameOwner = srcAny == dstAny
		}
	}
	var otherView S
	if sameOwner {
		if srcPriv {
			otherView = sharedBrick
		} else {
			otherView = privBrick
		}
	}
	return OverlayTransferRoute[S]{
		SourceOwner: srcOwner,
		DestOwner:   dstOwner,
		SymrefOwner: symOwner,
		OtherView:   otherView,
	}
}

func (s *Store) properties() reference.StoreProperties {
	if s.propsOverride != nil {
		return *cloneStorePropertiesPtr(s.propsOverride)
	}
	sharedProps := propertiesOf(s.shared)
	if s.private == nil {
		return sharedProps
	}
	privProps := propertiesOf(s.private)
	scope := sharedProps.AtomicScope
	if scope == reference.AtomicWholeStore && privProps.AtomicScope == reference.AtomicWholeStore {
		scope = reference.AtomicPerStack
	} else if privProps.AtomicScope > scope {
		scope = privProps.AtomicScope
	}
	refused := slices.Clone(sharedProps.RefusedTransitions)
	for _, rt := range privProps.RefusedTransitions {
		if !slices.Contains(refused, rt) {
			refused = append(refused, rt)
		}
	}
	if sharedProps.AtomicScope != reference.AtomicPerRef && privProps.AtomicScope != reference.AtomicPerRef {
		if !slices.Contains(refused, reference.TransitionCrossStackSwap) {
			refused = append(refused, reference.TransitionCrossStackSwap)
		}
	}
	return reference.StoreProperties{
		AtomicScope:           scope,
		ScanSnapshot:          false,
		CaseConflictsPossible: sharedProps.CaseConflictsPossible || privProps.CaseConflictsPossible,
		RefusedTransitions:    refused,
	}
}

func propertiesOf(st reference.Store) reference.StoreProperties {
	if pr, ok := reference.UnwrapAs[reference.PropertyReporter](st); ok {
		return pr.Properties()
	}
	return reference.StoreProperties{}
}

func (s *Store) reflogProperties() reflog.Properties {
	if s.logPropsOverride != nil {
		return *cloneReflogPropertiesPtr(s.logPropsOverride)
	}
	sharedProps, _ := reflog.PropertiesOf(s.shared)
	if s.private == nil {
		return sharedProps
	}
	privProps, _ := reflog.PropertiesOf(s.private)
	out := sharedProps
	if privProps.Retention == reflog.RetentionNone {
		out.Retention = reflog.RetentionNone
	}
	if !out.TrackedSymref.IsZero() && s.IsPrivate(out.TrackedSymref) {
		out.TrackedSymref = reference.Name{}
	}
	if !privProps.TrackedSymref.IsZero() && s.IsPrivate(privProps.TrackedSymref) {
		out.TrackedSymref = privProps.TrackedSymref
	}
	if !out.RetargetSymref.IsZero() && s.IsPrivate(out.RetargetSymref) {
		out.RetargetSymref = reference.Name{}
	}
	if !privProps.RetargetSymref.IsZero() && s.IsPrivate(privProps.RetargetSymref) {
		out.RetargetSymref = privProps.RetargetSymref
	}
	if privProps.MaxEntryBytes > 0 && (out.MaxEntryBytes == 0 || privProps.MaxEntryBytes < out.MaxEntryBytes) {
		out.MaxEntryBytes = privProps.MaxEntryBytes
	}
	if privProps.MaxRecordBytes > 0 && (out.MaxRecordBytes == 0 || privProps.MaxRecordBytes < out.MaxRecordBytes) {
		out.MaxRecordBytes = privProps.MaxRecordBytes
	}
	return out
}

// Lookup reads name from the partition selected by [Store.IsPrivate].
func (s *Store) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in Lookup is misuse")
	}
	target := s.shared
	if s.IsPrivate(name) {
		target = s.private
	}
	if s.needsOwnValidation(target) {
		return reference.LookupValidated(ctx, target, s.validator, name)
	}
	return target.Lookup(ctx, name)
}

// Each streams references matching prefix in unsigned-byte Name order across
// s's private and shared partitions.
func (s *Store) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("reference/partition: nil context.Context in Each is misuse")
	}
	if fn == nil {
		panic("reference/partition: nil callback in Each is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.mergePartitionScans(func(st reference.Store, cb func(reference.Ref) error) error {
		if s.needsOwnValidation(st) {
			return reference.EachValidated(ctx, st, s.validator, prefix, cb)
		}
		return st.Each(ctx, prefix, cb)
	}, fn)
}

func (s *Store) eachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("reference/partition: nil context.Context in EachPeeled is misuse")
	}
	if fn == nil {
		panic("reference/partition: nil callback in EachPeeled is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.mergePartitionScans(func(st reference.Store, cb func(reference.Ref) error) error {
		ps, ok := reference.UnwrapAs[reference.PeeledScanner](st)
		if !ok {
			return &reference.CapabilityUnavailableError{Capability: "reference.PeeledScanner"}
		}
		if s.needsOwnValidation(st) {
			return reference.EachPeeledValidated(ctx, s.validator, prefix, func(visit func(reference.Ref) error) error {
				return ps.EachPeeled(ctx, prefix, visit)
			}, cb)
		}
		return ps.EachPeeled(ctx, prefix, cb)
	}, fn)
}

func (s *Store) mergePartitionScans(
	scanPart func(st reference.Store, cb func(reference.Ref) error) error,
	fn func(reference.Ref) error,
) error {
	if s.private == nil {
		return scanPart(s.shared, fn)
	}

	var privRefs []reference.Ref
	if err := scanPart(s.private, func(r reference.Ref) error {
		if s.IsPrivateRaw(r.Name) {
			privRefs = append(privRefs, r)
		}
		return nil
	}); err != nil {
		return err
	}

	pIdx := 0
	if err := scanPart(s.shared, func(sRef reference.Ref) error {
		if s.IsPrivateRaw(sRef.Name) {
			return nil
		}
		for pIdx < len(privRefs) && privRefs[pIdx].Name < sRef.Name {
			if cErr := fn(privRefs[pIdx]); cErr != nil {
				return cErr
			}
			pIdx++
		}
		if pIdx < len(privRefs) && privRefs[pIdx].Name == sRef.Name {
			if cErr := fn(privRefs[pIdx]); cErr != nil {
				return cErr
			}
			pIdx++
			return nil
		}
		return fn(sRef)
	}); err != nil {
		return err
	}
	for pIdx < len(privRefs) {
		if cErr := fn(privRefs[pIdx]); cErr != nil {
			return cErr
		}
		pIdx++
	}
	return nil
}
