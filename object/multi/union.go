package multi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
)

// UnionOptions configures a [Union] or composite [Store].
type UnionOptions struct {
	// MinPrefixHexLen optionally enforces a minimum hexadecimal prefix length
	// for ResolvePrefix (for example, 4 for vanilla Git policy). Zero allows any
	// non-empty hexadecimal prefix up to format.HexSize().
	MinPrefixHexLen int
}

// DefaultUnionOptions returns standard [UnionOptions].
func DefaultUnionOptions() UnionOptions {
	return UnionOptions{}
}

// ReadTier is the read and enumeration capability interface required of each member of a union store.
type ReadTier interface {
	object.Formatter
	object.Checker
	object.Reader
	object.PrefixResolver
	object.Scanner
}

// Tier describes one read member in a composite [Union] or [Store].
//
// Local distinguishes owned local storage tiers (eligible for [Union.HasLocal],
// [Union.LocalEach], [Union.Age], [StoreOptions.Refresher], and
// [Union.VerifyPhysical]) from borrowed external tiers such as alternates
// (read-only fallback only).
type Tier struct {
	Reader ReadTier
	Local  bool
}

// LocalTier constructs an owned local [Tier].
func LocalTier(r ReadTier) Tier { return Tier{Reader: r, Local: true} }

// ExternalTier constructs a borrowed read-only external [Tier].
func ExternalTier(r ReadTier) Tier { return Tier{Reader: r, Local: false} }

// TierSource supplies the current ordered read tiers for an operation.
type TierSource interface {
	Tiers(ctx context.Context) ([]Tier, error)
}

// TierSourceFunc adapts a function to [TierSource].
type TierSourceFunc func(ctx context.Context) ([]Tier, error)

// Tiers invokes f(ctx).
func (f TierSourceFunc) Tiers(ctx context.Context) ([]Tier, error) {
	if f == nil {
		return nil, nil
	}
	return f(ctx)
}

type staticTierSource []Tier

func (s staticTierSource) Tiers(_ context.Context) ([]Tier, error) { return s, nil }

// StaticTiers returns a [TierSource] backed by a fixed slice of [Tier] values.
func StaticTiers(tiers ...Tier) TierSource {
	if len(tiers) == 0 {
		return staticTierSource{}
	}
	return staticTierSource(slices.Clone(tiers))
}

type ageReader interface {
	Age(ctx context.Context, id object.ID) (time.Time, error)
}

// Union is a read-only ordered union over zero or more [Tier] members supplied
// statically or dynamically via [TierSource].
type Union struct {
	format          object.Format
	minPrefixHexLen int
	staticTiers     []Tier
	src             TierSource
}

var (
	_ ReadTier                           = (*Union)(nil)
	_ object.StoredSizeReader            = (*Union)(nil)
	_ object.MemberReaderProvider        = (*Union)(nil)
	_ object.ContextMemberReaderProvider = (*Union)(nil)
	_ object.PhysicalVerifier            = (*Union)(nil)
	_ object.PhysicalOptionsVerifier     = (*Union)(nil)
	_ object.SourcePartitionProvider     = (*Union)(nil)
)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("multi: nil context.Context is misuse")
	}
	return ctx.Err()
}

func validateUnionConfig(format object.Format, opts UnionOptions) error {
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if opts.MinPrefixHexLen < 0 || opts.MinPrefixHexLen > format.HexSize() {
		return &object.InvalidPrefixError{
			Format: format,
			Prefix: fmt.Sprintf("min=%d", opts.MinPrefixHexLen),
		}
	}
	return nil
}

func validateTierSlice(format object.Format, tiers []Tier, panicPrefix string) error {
	for _, t := range tiers {
		if t.Reader == nil {
			panic(panicPrefix)
		}
		if !t.Reader.Format().Valid() {
			return &object.InvalidIDError{Format: t.Reader.Format()}
		}
		if t.Reader.Format() != format {
			return &object.FormatMismatchError{Expected: format, Actual: t.Reader.Format()}
		}
	}
	return nil
}

func validateTiers(format object.Format, tiers []Tier, panicPrefix string) ([]Tier, error) {
	if err := validateTierSlice(format, tiers, panicPrefix); err != nil {
		return nil, err
	}
	return slices.Clone(tiers), nil
}

// NewUnion creates a read-only [Union] for format over zero or more local member [ReadTier] values.
func NewUnion(format object.Format, members ...ReadTier) (*Union, error) {
	tiers := make([]Tier, len(members))
	for i, m := range members {
		if m == nil {
			panic("multi: nil ReadTier in NewUnion is misuse")
		}
		tiers[i] = LocalTier(m)
	}
	return NewDynamicUnion(format, StaticTiers(tiers...), UnionOptions{})
}

// NewDynamicUnion creates a read-only [Union] whose ordered local and external
// tiers are resolved per operation via src.
func NewDynamicUnion(format object.Format, src TierSource, opts UnionOptions) (*Union, error) {
	if err := validateUnionConfig(format, opts); err != nil {
		return nil, err
	}
	if st, ok := src.(staticTierSource); ok {
		validated, err := validateTiers(format, st, "multi: nil ReadTier in StaticTiers is misuse")
		if err != nil {
			return nil, err
		}
		return &Union{
			format:          format,
			minPrefixHexLen: opts.MinPrefixHexLen,
			staticTiers:     validated,
		}, nil
	}
	if fn, ok := src.(TierSourceFunc); ok && fn == nil {
		src = nil
	}
	if src == nil {
		panic("multi: nil TierSource in NewDynamicUnion is misuse")
	}
	return &Union{
		format:          format,
		minPrefixHexLen: opts.MinPrefixHexLen,
		src:             src,
	}, nil
}

func (u *Union) resolveTiers(ctx context.Context) ([]Tier, error) {
	if u.src == nil {
		return u.staticTiers, nil
	}
	raw, err := u.src.Tiers(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateTierSlice(u.format, raw, "multi: nil ReadTier from TierSource is misuse"); err != nil {
		return nil, err
	}
	return raw, nil
}

// Format returns the union's hash format.
func (u *Union) Format() object.Format { return u.format }

// MemberReadersContext resolves and returns the ordered underlying member
// readers of u under ctx, propagating cancellation and [TierSource] errors.
func (u *Union) MemberReadersContext(ctx context.Context) ([]object.Reader, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if u == nil {
		return nil, nil
	}
	tiers, err := u.resolveTiers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]object.Reader, len(tiers))
	for i, t := range tiers {
		out[i] = t.Reader
	}
	return out, nil
}

// MemberReaders returns the ordered underlying member readers of u.
func (u *Union) MemberReaders() []object.Reader {
	members, _ := u.MemberReadersContext(context.Background())
	return members
}

func combineUnionErrors(id object.ID, errs []error) error {
	for _, err := range errs {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	for _, err := range errs {
		if !errors.Is(err, object.ErrNotFound) {
			return object.AttachSourceErrorID(id, err)
		}
	}
	return &object.MissingObjectError{ID: id}
}

func hasStaleUnionError(errs []error) bool {
	for _, err := range errs {
		if errors.Is(err, object.ErrStale) {
			return true
		}
	}
	return false
}

func resolveRetriedUnionError(firstErr, secondErr error) error {
	if errors.Is(secondErr, context.Canceled) || errors.Is(secondErr, context.DeadlineExceeded) {
		return secondErr
	}
	if errors.Is(firstErr, object.ErrStale) && errors.Is(secondErr, object.ErrNotFound) {
		return firstErr
	}
	return secondErr
}

func (u *Union) hasInTiers(ctx context.Context, id object.ID, localOnly bool) (bool, error) {
	if err := object.AdmitLookup(ctx, u.format, id); err != nil {
		return false, err
	}
	for attempt := range 2 {
		tiers, err := u.resolveTiers(ctx)
		if err != nil {
			return false, object.AttachSourceErrorID(id, err)
		}
		var errs []error
		for _, t := range tiers {
			if localOnly && !t.Local {
				continue
			}
			has, hErr := t.Reader.Has(ctx, id)
			if hErr == nil && has {
				return true, nil
			}
			if hErr != nil {
				errs = append(errs, hErr)
			}
		}
		if len(errs) == 0 {
			return false, nil
		}
		if attempt == 0 && hasStaleUnionError(errs) && ctx.Err() == nil {
			continue
		}
		if combined := combineUnionErrors(id, errs); !errors.Is(combined, object.ErrNotFound) {
			return false, combined
		}
		return false, nil
	}
	return false, nil
}

// Has reports whether id is held in any member of u.
func (u *Union) Has(ctx context.Context, id object.ID) (bool, error) {
	return u.hasInTiers(ctx, id, false)
}

// HasLocal reports whether id is held in any local (`Local: true`) member of u.
func (u *Union) HasLocal(ctx context.Context, id object.ID) (bool, error) {
	return u.hasInTiers(ctx, id, true)
}

// StoredSize returns the stored on-disk byte size of id from the first member
// of u holding id.
func (u *Union) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	if err := object.AdmitLookup(ctx, u.format, id); err != nil {
		return 0, err
	}
	for attempt := range 2 {
		tiers, err := u.resolveTiers(ctx)
		if err != nil {
			return 0, object.AttachSourceErrorID(id, err)
		}
		anySupported := false
		var errs []error
		for _, t := range tiers {
			sz, sErr := object.StoredSize(ctx, t.Reader, id)
			if errors.Is(sErr, object.ErrCapabilityUnavailable) {
				continue
			}
			anySupported = true
			if sErr == nil {
				return sz, nil
			}
			errs = append(errs, sErr)
		}
		if !anySupported {
			return 0, &object.CapabilityUnavailableError{
				Capability: "object.StoredSizeReader",
				Subject:    "multi.Union.StoredSize",
			}
		}
		if attempt == 0 && hasStaleUnionError(errs) && ctx.Err() == nil {
			continue
		}
		return 0, combineUnionErrors(id, errs)
	}
	return 0, &object.MissingObjectError{ID: id}
}

type (
	tierHeaderReader interface {
		ReadHeader(ctx context.Context, id object.ID) (object.Kind, uint64, error)
	}
	tierSizedObjectOpener interface {
		OpenObjectSized(ctx context.Context, id object.ID) (object.Kind, uint64, io.ReadCloser, error)
	}
)

// Object acquires a lazy typed [object.Object] capability for id from the first
// member of u whose header read succeeds.
func (u *Union) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, u.format, id); err != nil {
		return nil, err
	}
	for attempt := range 2 {
		tiers, err := u.resolveTiers(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		var errs []error
		for _, t := range tiers {
			if hr, ok := t.Reader.(tierHeaderReader); ok {
				kind, sz, hErr := hr.ReadHeader(ctx, id)
				if hErr != nil {
					errs = append(errs, hErr)
					continue
				}
				return object.NewLazyObject(id, kind, &unionContent{union: u, id: id, kind: kind, size: sz, sizeKnown: true}, u)
			}
			obj, oErr := t.Reader.Object(ctx, id)
			if oErr != nil {
				errs = append(errs, oErr)
				continue
			}
			return object.NewLazyObject(id, obj.Kind(), &unionContent{union: u, id: id, kind: obj.Kind()}, u)
		}
		if attempt == 0 && hasStaleUnionError(errs) && ctx.Err() == nil {
			continue
		}
		return nil, combineUnionErrors(id, errs)
	}
	return nil, &object.MissingObjectError{ID: id}
}

type unionContent struct {
	union     *Union
	id        object.ID
	kind      object.Kind
	mu        sync.Mutex
	size      uint64
	sizeKnown bool
}

func (c *unionContent) recordOrVerifySize(sz uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sizeKnown {
		c.size = sz
		c.sizeKnown = true
		return true
	}
	return sz == c.size
}

func (c *unionContent) Size(ctx context.Context) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}
	var firstErr error
	for attempt := range 2 {
		tiers, err := c.union.resolveTiers(ctx)
		if err != nil {
			return 0, object.AttachSourceErrorID(c.id, err)
		}
		var errs []error
		for _, t := range tiers {
			var (
				kind object.Kind
				sz   uint64
			)
			if hr, ok := t.Reader.(tierHeaderReader); ok {
				var hErr error
				kind, sz, hErr = hr.ReadHeader(ctx, c.id)
				if hErr != nil {
					errs = append(errs, hErr)
					continue
				}
				if kind != c.kind {
					errs = append(errs, &object.CorruptError{ID: c.id})
					continue
				}
			} else {
				obj, oErr := t.Reader.Object(ctx, c.id)
				if oErr != nil {
					errs = append(errs, oErr)
					continue
				}
				if obj.Kind() != c.kind {
					errs = append(errs, &object.CorruptError{ID: c.id})
					continue
				}
				var szErr error
				sz, szErr = obj.Size(ctx)
				if szErr != nil {
					errs = append(errs, szErr)
					continue
				}
			}
			if !c.recordOrVerifySize(sz) {
				errs = append(errs, &object.CorruptError{ID: c.id})
				continue
			}
			return sz, nil
		}
		combined := combineUnionErrors(c.id, errs)
		if attempt == 0 && (hasStaleUnionError(errs) || errors.Is(combined, object.ErrNotFound)) && ctx.Err() == nil {
			firstErr = combined
			continue
		}
		if attempt == 1 && firstErr != nil {
			return 0, resolveRetriedUnionError(firstErr, combined)
		}
		return 0, combined
	}
	return 0, firstErr
}

func (c *unionContent) Open(ctx context.Context) (io.ReadCloser, error) {
	rc, _, err := c.OpenSized(ctx)
	return rc, err
}

func (c *unionContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	if err := checkContext(ctx); err != nil {
		return nil, 0, err
	}
	var firstErr error
	for attempt := range 2 {
		tiers, err := c.union.resolveTiers(ctx)
		if err != nil {
			return nil, 0, object.AttachSourceErrorID(c.id, err)
		}
		var errs []error
		for _, t := range tiers {
			var (
				kind object.Kind
				sz   uint64
				rc   io.ReadCloser
			)
			if so, ok := t.Reader.(tierSizedObjectOpener); ok {
				var oErr error
				kind, sz, rc, oErr = so.OpenObjectSized(ctx, c.id)
				if oErr != nil {
					errs = append(errs, oErr)
					continue
				}
				if kind != c.kind {
					_ = rc.Close()
					errs = append(errs, &object.CorruptError{ID: c.id})
					continue
				}
			} else {
				obj, oErr := t.Reader.Object(ctx, c.id)
				if oErr != nil {
					errs = append(errs, oErr)
					continue
				}
				if obj.Kind() != c.kind {
					errs = append(errs, &object.CorruptError{ID: c.id})
					continue
				}
				var openErr error
				rc, sz, openErr = object.OpenContentSized(ctx, obj)
				if openErr != nil {
					errs = append(errs, openErr)
					continue
				}
			}
			if !c.recordOrVerifySize(sz) {
				_ = rc.Close()
				errs = append(errs, &object.CorruptError{ID: c.id})
				continue
			}
			return rc, sz, nil
		}
		combined := combineUnionErrors(c.id, errs)
		if attempt == 0 && (hasStaleUnionError(errs) || errors.Is(combined, object.ErrNotFound)) && ctx.Err() == nil {
			firstErr = combined
			continue
		}
		if attempt == 1 && firstErr != nil {
			return nil, 0, resolveRetriedUnionError(firstErr, combined)
		}
		return nil, 0, combined
	}
	return nil, 0, firstErr
}

func (u *Union) eachInTiers(ctx context.Context, localOnly bool, fn func(object.ID) error) error {
	if fn == nil {
		panic("multi: nil Each callback is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	tiers, err := u.resolveTiers(ctx)
	if err != nil {
		return err
	}
	var ids []object.ID
	for _, t := range tiers {
		if localOnly && !t.Local {
			continue
		}
		if err := t.Reader.Each(ctx, func(id object.ID) error {
			ids = append(ids, id)
			return nil
		}); err != nil {
			return err
		}
	}
	object.SortIDs(ids)
	for _, id := range slices.Compact(ids) {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

// Each enumerates all unique object IDs across all members of u in canonical sorted order.
func (u *Union) Each(ctx context.Context, fn func(object.ID) error) error {
	return u.eachInTiers(ctx, false, fn)
}

// LocalEach enumerates all unique object IDs across local (`Local: true`) members
// of u in canonical sorted order.
func (u *Union) LocalEach(ctx context.Context, fn func(object.ID) error) error {
	return u.eachInTiers(ctx, true, fn)
}

// ResolvePrefix resolves hexPrefix (case-insensitively) across all members of u
// by delegating to each member's [object.PrefixResolver].
func (u *Union) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, u.format, u.minPrefixHexLen, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	tiers, err := u.resolveTiers(ctx)
	if err != nil {
		return object.ID{}, err
	}
	var matches []object.ID
	for _, t := range tiers {
		id, rErr := t.Reader.ResolvePrefix(ctx, norm)
		if rErr == nil {
			matches = append(matches, id)
			continue
		}
		var amb *object.AmbiguousPrefixError
		if errors.As(rErr, &amb) {
			matches = append(matches, amb.Candidates...)
			continue
		}
		if errors.Is(rErr, object.ErrNotFound) {
			continue
		}
		return object.ID{}, rErr
	}
	object.SortIDs(matches)
	matches = slices.Compact(matches)
	if len(matches) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matches) > 1 {
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
	return matches[0], nil
}

// Age returns the latest recorded modification time for id across local
// (`Local: true`) members of u that expose an Age(ctx, id) capability, or
// [*object.MissingObjectError] when no local tier holds id.
func (u *Union) Age(ctx context.Context, id object.ID) (time.Time, error) {
	if err := object.AdmitLookup(ctx, u.format, id); err != nil {
		return time.Time{}, err
	}
	tiers, err := u.resolveTiers(ctx)
	if err != nil {
		return time.Time{}, object.AttachSourceErrorID(id, err)
	}
	var (
		latest time.Time
		found  bool
	)
	for _, t := range tiers {
		if !t.Local {
			continue
		}
		ar, ok := object.UnwrapAs[ageReader](t.Reader)
		if !ok {
			continue
		}
		age, aErr := ar.Age(ctx, id)
		if aErr == nil {
			if !found || age.After(latest) {
				latest, found = age, true
			}
			continue
		}
		if errors.Is(aErr, object.ErrNotFound) {
			continue
		}
		return time.Time{}, object.AttachSourceErrorID(id, aErr)
	}
	if !found {
		return time.Time{}, &object.MissingObjectError{ID: id}
	}
	return latest, nil
}

// VerifyPhysical runs physical verification across all local (`Local: true`)
// members of u that implement [object.CompositePhysicalVerifier] or
// [object.PhysicalVerifier], skipping external (`Local: false`) tiers and
// merging their reports.
func (u *Union) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	return u.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{})
}

// VerifyPhysicalWithOptions runs physical verification with per-copy raw
// payload callbacks across all local (`Local: true`) members of u.
func (u *Union) VerifyPhysicalWithOptions(ctx context.Context, opts object.VerifyOptions) (object.VerifyReport, error) {
	if err := checkContext(ctx); err != nil {
		return object.VerifyReport{}, err
	}
	if u == nil {
		return object.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.PhysicalVerifier",
			Subject:    "multi.Union.VerifyPhysical",
		}
	}
	tiers, err := u.resolveTiers(ctx)
	if err != nil {
		return object.VerifyReport{}, err
	}
	var (
		report      object.VerifyReport
		verifiedAny bool
	)
	for _, t := range tiers {
		if !t.Local {
			continue
		}
		if cpv, ok := object.UnwrapAs[object.CompositePhysicalVerifier](t.Reader); ok {
			verifiedAny = true
			sub, vErr := cpv.VerifyCompositePhysical(ctx)
			report.Merge(sub)
			if vErr != nil {
				return report, vErr
			}
			continue
		}
		if pov, ok := object.UnwrapAs[object.PhysicalOptionsVerifier](t.Reader); ok {
			verifiedAny = true
			sub, vErr := pov.VerifyPhysicalWithOptions(ctx, opts)
			report.Merge(sub)
			if vErr != nil {
				return report, vErr
			}
			continue
		}
		if pv, ok := object.UnwrapAs[object.PhysicalVerifier](t.Reader); ok {
			if opts.OnRawCopy != nil {
				return report, &object.CapabilityUnavailableError{
					Capability: "object.PhysicalOptionsVerifier",
					Subject:    "multi.Union.VerifyPhysicalWithOptions",
				}
			}
			verifiedAny = true
			sub, vErr := pv.VerifyPhysical(ctx)
			report.Merge(sub)
			if vErr != nil {
				return report, vErr
			}
		}
	}
	if !verifiedAny {
		return object.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.PhysicalVerifier",
			Subject:    "multi.Union.VerifyPhysical",
		}
	}
	return report, nil
}

// LocalObjectSource returns a read-only [object.Reader] over u's local
// (`Local: true`) tiers when u also contains external (`Local: false`) tiers,
// or nil when u has no external tiers to partition off.
func (u *Union) LocalObjectSource() object.Reader {
	if u == nil {
		return nil
	}
	tiers, err := u.resolveTiers(context.Background())
	if err != nil {
		return nil
	}
	var local []Tier
	hasExternal := false
	for _, t := range tiers {
		if t.Local {
			local = append(local, t)
		} else {
			hasExternal = true
		}
	}
	if !hasExternal || len(local) == 0 {
		return nil
	}
	if len(local) == 1 {
		return local[0].Reader
	}
	return &Union{
		format:          u.format,
		minPrefixHexLen: u.minPrefixHexLen,
		staticTiers:     local,
	}
}

func expandAlternateReaders(roots []object.Reader) []object.Reader {
	var out []object.Reader
	var visited []object.Reader
	appendUnique := func(r object.Reader) {
		if r == nil {
			return
		}
		for _, prev := range out {
			if object.SameReader(prev, r) {
				return
			}
		}
		out = append(out, r)
	}
	var visit func(r object.Reader, depth int)
	visit = func(r object.Reader, depth int) {
		if r == nil || depth > 16 {
			return
		}
		for _, v := range visited {
			if object.SameReader(v, r) {
				return
			}
		}
		visited = append(visited, r)
		if spp, ok := object.UnwrapAs[object.SourcePartitionProvider](r); ok {
			loc := spp.LocalObjectSource()
			subAlts := spp.AlternateObjectSources()
			if loc != nil {
				if object.SameReader(loc, r) {
					appendUnique(r)
				} else {
					visit(loc, depth+1)
				}
			} else if len(subAlts) == 0 {
				appendUnique(r)
			}
			for _, sa := range subAlts {
				visit(sa, depth+1)
			}
			return
		}
		appendUnique(r)
	}
	for _, r := range roots {
		visit(r, 0)
	}
	return out
}

func (u *Union) rawExternalReaders() []object.Reader {
	if u == nil {
		return nil
	}
	tiers, err := u.resolveTiers(context.Background())
	if err != nil {
		return nil
	}
	var out []object.Reader
	for _, t := range tiers {
		if !t.Local && t.Reader != nil {
			out = append(out, t.Reader)
		}
	}
	return out
}

// AlternateObjectSources returns u's external (`Local: false`) tier readers in
// resolution order (expanding any nested [object.SourcePartitionProvider]),
// satisfying [object.SourcePartitionProvider].
func (u *Union) AlternateObjectSources() []object.Reader {
	raw := u.rawExternalReaders()
	if len(raw) == 0 {
		return nil
	}
	return expandAlternateReaders(raw)
}
