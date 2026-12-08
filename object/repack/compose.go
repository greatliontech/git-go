package repack

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/shallow"
)

// PackBrick is the single-brick pack storage subset of [PackHost], satisfied
// directly by a pack store brick or an in-memory pack archive.
//
// Implementations may optionally satisfy [object.Reader], [PinDeferrer],
// [ModTimeBumper], and [PackExporter]; [ComposeHost] detects and exposes those
// optional capabilities automatically unless overridden in [HostConfig].
type PackBrick interface {
	Format() object.Format
	RescanPacks(ctx context.Context) error
	Packs() []HostPack
	RetirePack(ctx context.Context, stem string) (string, error)
	WriteAndPublishPack(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec PackPublishSpec) (HostPack, error)
	WriteSplitPacks(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec PackPublishSpec) ([]HostPack, error)
}

// AlternatesSourceFunc adapts an ordinary function into an [AlternatesSource].
type AlternatesSourceFunc func(ctx context.Context) ([]object.Reader, error)

// AlternateReaders invokes f(ctx).
func (f AlternatesSourceFunc) AlternateReaders(ctx context.Context) ([]object.Reader, error) {
	if f == nil {
		return nil, nil
	}
	return f(ctx)
}

// HostConfig assembles a [PackHost] from an arbitrary combination of storage
// bricks and optional coordination callbacks without requiring fixed loose,
// MIDX, shallow, or alternates slots.
type HostConfig struct {
	Subject                  string
	Owner                    object.StoreID
	Clock                    object.Clock
	Packs                    PackBrick
	Reader                   object.Reader
	Loose                    LooseHost
	MIDX                     MIDXHost
	PinDeferrer              PinDeferrer
	ModTimeBumper            ModTimeBumper
	PackExporter             PackExporter
	Shallow                  shallow.Source
	Alternates               AlternatesSource
	Promisor                 PromisorHost
	Locker                   *gc.MaintenanceLocker
	MaintenanceHeldInContext func(ctx context.Context) bool
	HoldMaintenance          func(ctx context.Context, mode gc.MaintenanceLockMode, wait time.Duration, fn func(ctx context.Context, hold gc.MaintenanceHold) error) error
	Precious                 func() bool
	SyncPriorDurable         func(ctx context.Context) error
	SyncInfoPacks            func(ctx context.Context) error
	ReclaimStaleArtifacts    func(ctx context.Context, cutoff time.Time, hasGrace bool) (reclaimedTemps, reclaimedOrphans []string)
}

type (
	durabilitySyncerFunc       func(ctx context.Context) error
	infoPacksSyncerFunc        func(ctx context.Context) error
	staleArtifactReclaimerFunc func(ctx context.Context, cutoff time.Time, hasGrace bool) ([]string, []string)

	composedHost struct {
		subject     string
		owner       object.StoreID
		clock       object.Clock
		packs       PackBrick
		reader      object.Reader
		midx        MIDXHost
		locker      *gc.MaintenanceLocker
		heldInCtxFn func(ctx context.Context) bool
		holdMaintFn func(ctx context.Context, mode gc.MaintenanceLockMode, wait time.Duration, fn func(ctx context.Context, hold gc.MaintenanceHold) error) error
		preciousFn  func() bool
		roundGen    atomic.Uint64
		caps        []any
	}

	composedReader struct {
		format  object.Format
		members []object.Reader
	}

	emptyReader struct {
		format object.Format
	}

	hostDeleter struct {
		host PackHost
	}
)

var (
	_ PackHost                    = (*composedHost)(nil)
	_ HostCapabilities            = (*composedHost)(nil)
	_ object.Formatter            = (*composedReader)(nil)
	_ object.Reader               = (*composedReader)(nil)
	_ object.MemberReaderProvider = (*composedReader)(nil)
	_ object.Formatter            = emptyReader{}
	_ object.Reader               = emptyReader{}
	_ object.Deleter              = hostDeleter{}
)

func (f durabilitySyncerFunc) SyncPriorDurable(ctx context.Context) error { return f(ctx) }
func (f infoPacksSyncerFunc) SyncInfoPacksIfPresent(ctx context.Context) error {
	return f(ctx)
}
func (f staleArtifactReclaimerFunc) ReclaimStaleArtifacts(ctx context.Context, cutoff time.Time, hasGrace bool) ([]string, []string) {
	return f(ctx, cutoff, hasGrace)
}

func (r *composedReader) Format() object.Format { return r.format }

func (r *composedReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, err
	}
	var firstNotFound error
	for _, m := range r.members {
		obj, err := m.Object(ctx, id)
		if err == nil {
			return object.BindReader(obj, r), nil
		}
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, object.ErrStale) {
			if firstNotFound == nil {
				firstNotFound = err
			}
			continue
		}
		return nil, err
	}
	if firstNotFound != nil {
		return nil, firstNotFound
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (r *composedReader) MemberReaders() []object.Reader {
	return slices.Clone(r.members)
}

func (r emptyReader) Format() object.Format { return r.format }

func (r emptyReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, err
	}
	return nil, &object.MissingObjectError{ID: id}
}

// ComposeHost constructs a [PackHost] from cfg, dynamically exposing only the
// non-nil optional capabilities configured on cfg or implemented by cfg.Packs.
func ComposeHost(cfg HostConfig) PackHost {
	if fn, ok := cfg.Clock.(object.ClockFunc); ok && fn == nil {
		cfg.Clock = nil
	}
	if fn, ok := cfg.Alternates.(AlternatesSourceFunc); ok && fn == nil {
		cfg.Alternates = nil
	}
	if cfg.Packs == nil {
		panic("repack: nil HostConfig.Packs in ComposeHost is misuse")
	}
	subject := cmp.Or(cfg.Subject, "object/repack")
	clk := cmp.Or(cfg.Clock, object.SystemClock())
	h := &composedHost{
		subject:     subject,
		owner:       cfg.Owner,
		clock:       clk,
		packs:       cfg.Packs,
		midx:        cfg.MIDX,
		heldInCtxFn: cfg.MaintenanceHeldInContext,
		holdMaintFn: cfg.HoldMaintenance,
		preciousFn:  cfg.Precious,
	}
	if !h.owner.IsSet() {
		h.owner = object.NewStoreID()
	}
	if cfg.Locker != nil {
		h.locker = cfg.Locker
	} else {
		h.locker = gc.NewMaintenanceLocker(h.owner, subject)
	}

	if cfg.Reader != nil {
		h.reader = cfg.Reader
	} else {
		pr, hasPackR := cfg.Packs.(object.Reader)
		lr, hasLooseR := cfg.Loose.(object.Reader)
		switch {
		case hasPackR && hasLooseR:
			h.reader = &composedReader{
				format:  cfg.Packs.Format(),
				members: []object.Reader{pr, lr},
			}
		case hasPackR:
			h.reader = pr
		case hasLooseR:
			h.reader = lr
		default:
			h.reader = emptyReader{format: cfg.Packs.Format()}
		}
	}

	var caps []any
	if cfg.Loose != nil {
		caps = append(caps, cfg.Loose)
	}
	pd := cfg.PinDeferrer
	if pd == nil {
		pd, _ = cfg.Packs.(PinDeferrer)
	}
	if pd != nil {
		caps = append(caps, pd)
	}
	mb := cfg.ModTimeBumper
	if mb == nil {
		mb, _ = cfg.Packs.(ModTimeBumper)
	}
	if mb != nil {
		caps = append(caps, mb)
	}
	pe := cfg.PackExporter
	if pe == nil {
		pe, _ = cfg.Packs.(PackExporter)
	}
	if pe != nil {
		caps = append(caps, pe)
	}
	if cfg.Shallow != nil {
		caps = append(caps, cfg.Shallow)
	}
	if cfg.Alternates != nil {
		caps = append(caps, cfg.Alternates)
	}
	if cfg.Promisor != nil {
		caps = append(caps, cfg.Promisor)
	}
	if cfg.SyncPriorDurable != nil {
		caps = append(caps, durabilitySyncerFunc(cfg.SyncPriorDurable))
	}
	if cfg.SyncInfoPacks != nil {
		caps = append(caps, infoPacksSyncerFunc(cfg.SyncInfoPacks))
	}
	if cfg.ReclaimStaleArtifacts != nil {
		caps = append(caps, staleArtifactReclaimerFunc(cfg.ReclaimStaleArtifacts))
	}
	h.caps = caps
	return h
}

func (h *composedHost) Subject() string       { return h.subject }
func (h *composedHost) Owner() object.StoreID { return h.owner }
func (h *composedHost) Format() object.Format { return h.packs.Format() }
func (h *composedHost) Clock() object.Clock   { return h.clock }
func (h *composedHost) RoundGen() uint64      { return h.roundGen.Load() }
func (h *composedHost) BumpRoundGen()         { h.roundGen.Add(1) }
func (h *composedHost) MIDX() MIDXHost        { return h.midx }
func (h *composedHost) Reader() object.Reader { return h.reader }
func (h *composedHost) Packs() []HostPack     { return h.packs.Packs() }
func (h *composedHost) RescanPacks(ctx context.Context) error {
	return h.packs.RescanPacks(ctx)
}
func (h *composedHost) RetirePack(ctx context.Context, stem string) (string, error) {
	return h.packs.RetirePack(ctx, stem)
}
func (h *composedHost) WriteAndPublishPack(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec PackPublishSpec) (HostPack, error) {
	return h.packs.WriteAndPublishPack(ctx, src, ids, wOpts, spec)
}
func (h *composedHost) WriteSplitPacks(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec PackPublishSpec) ([]HostPack, error) {
	return h.packs.WriteSplitPacks(ctx, src, ids, wOpts, spec)
}

func (h *composedHost) Precious() bool {
	if h.preciousFn != nil {
		return h.preciousFn()
	}
	return false
}

func (h *composedHost) MaintenanceHeldInContext(ctx context.Context) bool {
	if h.heldInCtxFn != nil {
		return h.heldInCtxFn(ctx)
	}
	return h.locker.HeldInContext(ctx)
}

func (h *composedHost) HoldMaintenance(ctx context.Context, mode gc.MaintenanceLockMode, waitBound time.Duration, fn func(ctx context.Context, hold gc.MaintenanceHold) error) error {
	if h.holdMaintFn != nil {
		return h.holdMaintFn(ctx, mode, waitBound, fn)
	}
	return h.locker.Hold(ctx, mode, waitBound, fn)
}

func (h *composedHost) InterceptedHostCapabilities() []any {
	return slices.Clone(h.caps)
}

// NewDeleter adapts any [PackHost] into an [object.Deleter] delegating to
// [DeleteObjects].
func NewDeleter(host PackHost) object.Deleter {
	if host == nil {
		panic("repack: nil PackHost in NewDeleter is misuse")
	}
	return hostDeleter{host: host}
}

func (d hostDeleter) Delete(ctx context.Context, ids ...object.ID) error {
	return DeleteObjects(ctx, d.host, ids...)
}
