package repack_test

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
)

type memClock struct {
	mu  sync.Mutex
	now time.Time
}

func newMemClock(now time.Time) *memClock {
	return &memClock{now: now.UTC()}
}

func (c *memClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *memClock) Step() time.Duration { return time.Nanosecond }

func mustBlob(data string) object.Blob {
	b, err := object.NewBlob(context.Background(), object.SHA1, object.NewBytesContent([]byte(data)))
	if err != nil {
		panic(err)
	}
	return b
}

func mustTree(name string, target object.Blob) object.Object {
	entry, err := object.NewEntry(name, object.ModeRegular, target)
	if err != nil {
		panic(err)
	}
	tree, err := object.NewTree(context.Background(), object.SHA1, []object.Entry{entry})
	if err != nil {
		panic(err)
	}
	raw, err := object.ReadAll(context.Background(), tree)
	if err != nil {
		panic(err)
	}
	standalone, err := object.NewLazyObject(tree.ID(), object.KindTree, object.NewBytesContent(raw), nil)
	if err != nil {
		panic(err)
	}
	return standalone
}

type memPack struct {
	hp   repack.HostPack
	objs map[object.ID]object.Object
}

type noopCloser struct{}

func (noopCloser) Close() error { return nil }

type memMIDXHost struct {
	host             *memPackHost
	single           *midx.Decoded
	layers           []*midx.Decoded
	multiChainCount  int
	lockAcquisitions int
	writeCalls       int
	retireCalls      int
	retireErr        error
	lastWriteSpec    repack.MIDXWriteSpec
}

func (m *memMIDXHost) AcquireLock(ctx context.Context, _ time.Duration) (io.Closer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.lockAcquisitions++
	return noopCloser{}, nil
}

func (m *memMIDXHost) ActiveLayers() []*midx.Decoded {
	if m.single != nil {
		return []*midx.Decoded{m.single}
	}
	return slices.Clone(m.layers)
}

func (m *memMIDXHost) LoadSingleLayer(chainUnsupportedReason string) (*midx.Decoded, string, bool, error) {
	if m.multiChainCount > 1 {
		return nil, "mem://multi-pack-index-chain", false, &midx.InvalidOptionsError{
			Field:  "IncrementalChain",
			Value:  strconv.Itoa(m.multiChainCount),
			Reason: chainUnsupportedReason,
		}
	}
	if m.single != nil {
		return m.single, "mem://multi-pack-index", true, nil
	}
	if len(m.layers) == 1 {
		return m.layers[0], "mem://multi-pack-index-layer", true, nil
	}
	return nil, "", false, nil
}

func (m *memMIDXHost) WriteLocked(ctx context.Context, spec repack.MIDXWriteSpec) (repack.MIDXWriteOutcome, error) {
	if err := ctx.Err(); err != nil {
		return repack.MIDXWriteOutcome{}, err
	}
	if spec.WriteBitmap && spec.BitmapGenerator == nil {
		return repack.MIDXWriteOutcome{}, &object.CapabilityUnavailableError{
			Capability: "BitmapGenerator",
			Subject:    m.host.Subject(),
		}
	}
	m.writeCalls++
	m.lastWriteSpec = spec
	packs := m.host.Packs()
	var cands []midx.PackCandidate
	for _, pf := range packs {
		nEntries := pf.Index.Count()
		entries := make([]pack.IndexEntry, nEntries)
		for i := range nEntries {
			entries[i] = pf.Index.Entry(i)
		}
		cands = append(cands, midx.PackCandidate{
			IdxName: pf.Name + ".idx",
			Mtime:   pf.ModTime,
			Entries: entries,
		})
	}
	if len(cands) == 0 {
		m.single = nil
		return repack.MIDXWriteOutcome{Unchanged: true}, nil
	}
	packNames, entries, _, err := midx.SelectLocations(cands, midx.Version1, "", spec.WriteReverseIndex || spec.WriteBitmap, nil)
	if err != nil {
		return repack.MIDXWriteOutcome{}, err
	}
	raw, checksum, err := midx.Encode(m.host.format, midx.Version1, packNames, entries)
	if err != nil {
		return repack.MIDXWriteOutcome{}, err
	}
	dec, err := midx.OpenView(m.host.format, raw)
	if err != nil {
		return repack.MIDXWriteOutcome{}, err
	}
	if spec.WriteBitmap && spec.BitmapGenerator != nil {
		order := make([]uint32, len(entries))
		for i := range order {
			order[i] = uint32(i)
		}
		if _, err := spec.BitmapGenerator(ctx, order); err != nil {
			return repack.MIDXWriteOutcome{}, err
		}
		dec.HasBTMP = true
	}
	dec.HasRIDX = spec.WriteReverseIndex
	m.single = dec
	m.layers = nil
	written := []string{"mem://multi-pack-index"}
	if spec.WriteReverseIndex {
		written = append(written, "mem://multi-pack-index.rev")
	}
	if spec.WriteBitmap {
		written = append(written, "mem://multi-pack-index.bitmap")
	}
	return repack.MIDXWriteOutcome{
		Checksum:     checksum,
		WrittenPaths: written,
		ObjectCount:  len(entries),
	}, nil
}

func (m *memMIDXHost) NeedsRetireForStems(stems map[string]bool) bool {
	for _, dec := range m.ActiveLayers() {
		for _, pn := range dec.PackNames {
			if stems[pack.TrimStem(pn)] {
				return true
			}
		}
	}
	return false
}

func (m *memMIDXHost) RetireActive(ctx context.Context, _ time.Duration) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.retireErr != nil {
		return nil, m.retireErr
	}
	m.retireCalls++
	if m.single == nil && len(m.layers) == 0 {
		return nil, nil
	}
	m.single = nil
	m.layers = nil
	return []string{"mem://multi-pack-index"}, nil
}

type memPackHost struct {
	owner              object.StoreID
	format             object.Format
	clock              *memClock
	subject            string
	precious           bool
	promisorConfigured bool
	roundGen           uint64
	locker             *gc.MaintenanceLocker
	midx               *memMIDXHost

	looseObjs             map[object.ID]object.Object
	looseAges             map[object.ID]time.Time
	packs                 []*memPack
	deferredStems         map[string]bool
	pinnedStems           map[string]bool
	retirePinStems        map[string]bool
	alternates            []object.Reader
	alternateReadersF     func(ctx context.Context) ([]object.Reader, error)
	shallowBoundary       []object.ID
	tempArtifacts         map[string]time.Time
	orphanArtifacts       map[string]time.Time
	exportedSpecs         []repack.PackExportSpec
	publishedSpecs        []repack.PackPublishSpec
	publishedWriteOpts    []pack.WriteOptions
	syncPriorDurableCalls int
	syncPriorDurableErr   error
	syncInfoPacksCalls    int
	syncInfoPacksErr      error
	onWritePublish        func(hp repack.HostPack)
	onHoldMaintenance     func(mode gc.MaintenanceLockMode)
	packSeq               int
	contentAddressedNames bool

	invalidateOnScan bool
}

func newMemPackHost(format object.Format, now time.Time) *memPackHost {
	h := &memPackHost{
		owner:           object.NewStoreID(),
		format:          format,
		clock:           newMemClock(now),
		subject:         "mem://objects",
		looseObjs:       make(map[object.ID]object.Object),
		looseAges:       make(map[object.ID]time.Time),
		deferredStems:   make(map[string]bool),
		pinnedStems:     make(map[string]bool),
		retirePinStems:  make(map[string]bool),
		tempArtifacts:   make(map[string]time.Time),
		orphanArtifacts: make(map[string]time.Time),
	}
	h.locker = gc.NewMaintenanceLocker(h.owner, h.subject)
	h.midx = &memMIDXHost{host: h}
	return h
}

func buildMemPackIndex(format object.Format, stem string, ids []object.ID) *pack.Index {
	sorted := slices.Clone(ids)
	object.SortIDs(sorted)
	sorted = slices.Compact(sorted)
	entries := make([]pack.IndexEntry, len(sorted))
	for i, id := range sorted {
		entries[i] = pack.IndexEntry{
			ID:       id,
			Offset:   uint64(pack.HeaderSize + i*64),
			CRC32:    uint32(i + 1),
			HasCRC32: true,
		}
	}
	packSum, err := pack.ComputeRawStreamDigest(format, []byte("pack:"+stem))
	if err != nil {
		panic(err)
	}
	rawIdx, err := pack.EncodeIndexV2(format, entries, packSum)
	if err != nil {
		panic(err)
	}
	idx, err := pack.OpenIndexView(format, rawIdx)
	if err != nil {
		panic(err)
	}
	return idx
}

func (h *memPackHost) setPackSize(stem string, size uint64) {
	for _, mp := range h.packs {
		if mp.hp.Name == stem {
			mp.hp.PackSize = size
			return
		}
	}
}

func (h *memPackHost) putLoose(obj object.Object, modTime time.Time) object.ID {
	h.looseObjs[obj.ID()] = obj
	h.looseAges[obj.ID()] = modTime.UTC()
	return obj.ID()
}

func (h *memPackHost) addPack(objs []object.Object, modTime time.Time, spec repack.PackPublishSpec) repack.HostPack {
	objMap := make(map[object.ID]object.Object, len(objs))
	ids := make([]object.ID, 0, len(objs))
	for _, o := range objs {
		objMap[o.ID()] = o
		ids = append(ids, o.ID())
	}
	var stem string
	if h.contentAddressedNames {
		sorted := slices.Clone(ids)
		object.SortIDs(sorted)
		sorted = slices.Compact(sorted)
		var key []byte
		for _, id := range sorted {
			key = append(key, id.RawBytes()...)
		}
		sum, err := pack.ComputeRawStreamDigest(h.format, key)
		if err != nil {
			panic(err)
		}
		stem = "pack-" + sum.String()
	} else {
		h.packSeq++
		stem = fmt.Sprintf("pack-%04d", h.packSeq)
	}
	idx := buildMemPackIndex(h.format, stem, ids)
	nEntries := idx.Count()
	var mtimes []uint32
	cruft := len(spec.CruftMtimes) > 0
	if cruft {
		mtimes = make([]uint32, nEntries)
		for i := range nEntries {
			e := idx.Entry(i)
			if mt, ok := spec.CruftMtimes[e.ID]; ok {
				mtimes[i] = mt
			} else {
				mtimes[i] = uint32(max(int64(0), modTime.Unix()))
			}
		}
	}
	hp := repack.HostPack{
		Name:               stem,
		ID:                 stem + ".pack",
		IdxID:              stem + ".idx",
		PackSize:           uint64(pack.HeaderSize + nEntries*64 + h.format.RawSize()),
		ModTime:            modTime.UTC(),
		IdxModTime:         modTime.UTC(),
		Keep:               spec.Keep,
		Promisor:           spec.Promisor,
		Cruft:              cruft,
		ReverseIndexLoaded: spec.WriteReverseIndex,
		Index:              idx,
		Mtimes:             mtimes,
		PromisorRefs:       slices.Clone(spec.PromisorRefs),
	}
	for i, existing := range h.packs {
		if existing.hp.Name == stem {
			h.packs[i] = &memPack{hp: hp, objs: objMap}
			return hp
		}
	}
	h.packs = append(h.packs, &memPack{hp: hp, objs: objMap})
	return hp
}

func (h *memPackHost) Subject() string          { return h.subject }
func (h *memPackHost) Owner() object.StoreID    { return h.owner }
func (h *memPackHost) Format() object.Format    { return h.format }
func (h *memPackHost) Clock() object.Clock      { return h.clock }
func (h *memPackHost) Precious() bool           { return h.precious }
func (h *memPackHost) PromisorConfigured() bool { return h.promisorConfigured }
func (h *memPackHost) RoundGen() uint64         { return h.roundGen }
func (h *memPackHost) BumpRoundGen()            { h.roundGen++ }
func (h *memPackHost) MIDX() repack.MIDXHost {
	if h.midx == nil {
		return nil
	}
	return h.midx
}
func (h *memPackHost) RescanPacks(ctx context.Context) error { return ctx.Err() }

func (h *memPackHost) MaintenanceHeldInContext(ctx context.Context) bool {
	return h.locker.HeldInContext(ctx)
}

func (h *memPackHost) HoldMaintenance(ctx context.Context, mode gc.MaintenanceLockMode, waitBound time.Duration, fn func(context.Context, gc.MaintenanceHold) error) error {
	if h.onHoldMaintenance != nil {
		h.onHoldMaintenance(mode)
	}
	return h.locker.Hold(ctx, mode, waitBound, fn)
}

func (h *memPackHost) Packs() []repack.HostPack {
	out := make([]repack.HostPack, len(h.packs))
	for i, mp := range h.packs {
		out[i] = mp.hp
	}
	return out
}

func (h *memPackHost) DeferredPacks() []repack.HostPack {
	var out []repack.HostPack
	for _, mp := range h.packs {
		if h.deferredStems[mp.hp.Name] {
			out = append(out, mp.hp)
		}
	}
	return out
}

func (h *memPackHost) HasActivePins(stem string) bool { return h.pinnedStems[stem] }
func (h *memPackHost) DeferPack(stem string)          { h.deferredStems[stem] = true }
func (h *memPackHost) ClearDeferredPack(stem string)  { delete(h.deferredStems, stem) }

func (h *memPackHost) RetirePack(ctx context.Context, stem string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if h.retirePinStems[stem] {
		h.deferredStems[stem] = true
		return "", &repack.PackPinnedError{Pack: stem}
	}
	delete(h.deferredStems, stem)
	for i, mp := range h.packs {
		if mp.hp.Name == stem {
			id := mp.hp.PackIdentifier()
			h.packs = slices.Delete(h.packs, i, i+1)
			return id, nil
		}
	}
	return stem + ".pack", nil
}

func (h *memPackHost) BumpPackModTime(ctx context.Context, stem string, minTime time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, mp := range h.packs {
		if mp.hp.Name == stem && mp.hp.ModTime.Before(minTime) {
			mp.hp.ModTime = minTime.UTC()
		}
	}
	return nil
}

func (h *memPackHost) WriteAndPublishPack(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec repack.PackPublishSpec) (repack.HostPack, error) {
	if _, err := pack.ValidateWriteOptions(ctx, src, ids, wOpts); err != nil {
		return repack.HostPack{}, err
	}
	objs := make([]object.Object, 0, len(ids))
	for _, id := range ids {
		obj, err := src.Object(ctx, id)
		if err != nil {
			return repack.HostPack{}, err
		}
		objs = append(objs, obj)
	}
	h.publishedSpecs = append(h.publishedSpecs, spec)
	h.publishedWriteOpts = append(h.publishedWriteOpts, wOpts)
	mt := spec.ModTime
	if mt.IsZero() {
		mt = h.clock.Now()
	}
	hp := h.addPack(objs, mt, spec)
	if h.onWritePublish != nil {
		h.onWritePublish(hp)
	}
	return hp, nil
}

func (h *memPackHost) WriteSplitPacks(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec repack.PackPublishSpec) ([]repack.HostPack, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if _, err := pack.ValidateWriteOptions(ctx, src, ids, wOpts); err != nil {
		return nil, err
	}
	if wOpts.MaxPackSize > 0 {
		splitRes, err := pack.WriteSplit(ctx, src, ids, wOpts)
		if err != nil {
			return nil, err
		}
		out := make([]repack.HostPack, 0, len(splitRes.Packs))
		for _, sp := range splitRes.Packs {
			hp, pErr := h.WriteAndPublishPack(ctx, src, sp.ObjectIDs, wOpts, spec)
			if pErr != nil {
				return nil, pErr
			}
			hp.PackSize = sp.ByteCount
			h.packs[len(h.packs)-1].hp.PackSize = sp.ByteCount
			out = append(out, hp)
		}
		return out, nil
	}
	hp, err := h.WriteAndPublishPack(ctx, src, ids, wOpts, spec)
	if err != nil {
		return nil, err
	}
	return []repack.HostPack{hp}, nil
}

func (h *memPackHost) ExportPacks(ctx context.Context, src object.Reader, spec repack.PackExportSpec) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, id := range spec.IDs {
		if _, err := src.Object(ctx, id); err != nil {
			return nil, err
		}
	}
	h.exportedSpecs = append(h.exportedSpecs, spec)
	path := fmt.Sprintf("%s-%d.pack", cmp.Or(spec.DestPrefix, "export"), len(h.exportedSpecs))
	return []string{path}, nil
}

func (h *memPackHost) ScanLoose(ctx context.Context) (map[object.ID]time.Time, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.invalidateOnScan {
		h.locker.InvalidateFence()
	}
	return maps.Clone(h.looseAges), nil
}

func (h *memPackHost) WriteLooseObject(ctx context.Context, id object.ID, kind object.Kind, payload []byte, modTime time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	obj, err := object.NewLazyObject(id, kind, object.NewBytesContent(slices.Clone(payload)), nil)
	if err != nil {
		return err
	}
	if modTime.IsZero() {
		modTime = h.clock.Now()
	}
	h.looseObjs[id] = obj
	h.looseAges[id] = modTime.UTC()
	return nil
}

func (h *memPackHost) UpdateLooseAge(ctx context.Context, id object.ID, modTime time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := h.looseObjs[id]; ok {
		h.looseAges[id] = modTime.UTC()
	}
	return nil
}

func (h *memPackHost) DeleteLoose(ctx context.Context, id object.ID) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	delete(h.looseObjs, id)
	delete(h.looseAges, id)
	return "loose/" + id.String(), nil
}

func (h *memPackHost) AlternateReaders(ctx context.Context) ([]object.Reader, error) {
	if h.alternateReadersF != nil {
		return h.alternateReadersF(ctx)
	}
	return slices.Clone(h.alternates), nil
}

func (h *memPackHost) SyncPriorDurable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.syncPriorDurableCalls++
	return h.syncPriorDurableErr
}

func (h *memPackHost) SyncInfoPacksIfPresent(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.syncInfoPacksCalls++
	return h.syncInfoPacksErr
}

func (h *memPackHost) ShallowBoundary(_ context.Context) ([]object.ID, error) {
	return slices.Clone(h.shallowBoundary), nil
}

func (h *memPackHost) PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error) {
	out := make(map[object.ID]object.ID)
	for _, mp := range h.packs {
		if !mp.hp.Promisor {
			continue
		}
		for _, r := range mp.hp.PromisorRefs {
			if r.ID.IsSet() && !r.ID.IsNull() {
				out[r.ID] = object.ID{}
			}
		}
		for id, obj := range mp.objs {
			if obj.Kind() == object.KindBlob {
				continue
			}
			payload, err := object.ReadAll(ctx, obj)
			if err != nil {
				return nil, err
			}
			links, err := object.ReadLinks(h.format, obj.Kind(), payload)
			if err != nil {
				return nil, err
			}
			for _, link := range links {
				out[link.ID] = id
			}
		}
	}
	return out, nil
}

func (h *memPackHost) ReclaimStaleArtifacts(_ context.Context, cutoff time.Time, hasGrace bool) ([]string, []string) {
	var temps, orphans []string
	for name, mt := range h.tempArtifacts {
		if !hasGrace || !mt.After(cutoff) {
			temps = append(temps, name)
			delete(h.tempArtifacts, name)
		}
	}
	for name, mt := range h.orphanArtifacts {
		if !hasGrace || !mt.After(cutoff) {
			orphans = append(orphans, name)
			delete(h.orphanArtifacts, name)
		}
	}
	slices.Sort(temps)
	slices.Sort(orphans)
	return temps, orphans
}

func (h *memPackHost) Reader() object.Reader { return (*memHostReader)(h) }

type memHostReader memPackHost

func (r *memHostReader) Format() object.Format { return r.format }

func (r *memHostReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, r.format, id); err != nil {
		return nil, err
	}
	for _, mp := range r.packs {
		if obj, ok := mp.objs[id]; ok {
			return obj, nil
		}
	}
	if obj, ok := r.looseObjs[id]; ok {
		return obj, nil
	}
	for _, alt := range r.alternates {
		if obj, err := alt.Object(ctx, id); err == nil {
			return obj, nil
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (r *memHostReader) Has(ctx context.Context, id object.ID) (bool, error) {
	_, err := r.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	return false, nil
}

// packOnlyHost implements ONLY the 16 minimal PackHost methods (with MIDX() == nil)
// and implements NONE of the optional capability interfaces (neither LooseHost,
// PinDeferrer, ModTimeBumper, nor any directory/promisor capabilities).
type packOnlyHost struct {
	inner *memPackHost
}

func newPackOnlyHost(format object.Format, now time.Time) *packOnlyHost {
	inner := newMemPackHost(format, now)
	inner.midx = nil
	return &packOnlyHost{inner: inner}
}

func (p *packOnlyHost) Subject() string                       { return p.inner.Subject() }
func (p *packOnlyHost) Owner() object.StoreID                 { return p.inner.Owner() }
func (p *packOnlyHost) Format() object.Format                 { return p.inner.Format() }
func (p *packOnlyHost) Clock() object.Clock                   { return p.inner.Clock() }
func (p *packOnlyHost) Precious() bool                        { return p.inner.Precious() }
func (p *packOnlyHost) RoundGen() uint64                      { return p.inner.RoundGen() }
func (p *packOnlyHost) BumpRoundGen()                         { p.inner.BumpRoundGen() }
func (p *packOnlyHost) MIDX() repack.MIDXHost                 { return nil }
func (p *packOnlyHost) RescanPacks(ctx context.Context) error { return p.inner.RescanPacks(ctx) }
func (p *packOnlyHost) Packs() []repack.HostPack              { return p.inner.Packs() }
func (p *packOnlyHost) Reader() object.Reader                 { return p.inner.Reader() }

func (p *packOnlyHost) MaintenanceHeldInContext(ctx context.Context) bool {
	return p.inner.MaintenanceHeldInContext(ctx)
}

func (p *packOnlyHost) HoldMaintenance(ctx context.Context, mode gc.MaintenanceLockMode, waitBound time.Duration, fn func(context.Context, gc.MaintenanceHold) error) error {
	return p.inner.HoldMaintenance(ctx, mode, waitBound, fn)
}

func (p *packOnlyHost) RetirePack(ctx context.Context, stem string) (string, error) {
	return p.inner.RetirePack(ctx, stem)
}

func (p *packOnlyHost) WriteAndPublishPack(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec repack.PackPublishSpec) (repack.HostPack, error) {
	return p.inner.WriteAndPublishPack(ctx, src, ids, wOpts, spec)
}

func (p *packOnlyHost) WriteSplitPacks(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec repack.PackPublishSpec) ([]repack.HostPack, error) {
	return p.inner.WriteSplitPacks(ctx, src, ids, wOpts, spec)
}

// minimalPackHost implements PackHost + LooseHost + PinDeferrer + ModTimeBumper
// without PackExporter, AlternatesSource, ShallowSource, PromisorHost, DurabilitySyncer,
// InfoPacksSyncer, StaleArtifactReclaimer, or MIDX.
type minimalPackHost struct {
	packOnlyHost
}

func newMinimalPackHost(format object.Format, now time.Time) *minimalPackHost {
	return &minimalPackHost{packOnlyHost: *newPackOnlyHost(format, now)}
}

func (m *minimalPackHost) DeferredPacks() []repack.HostPack { return m.inner.DeferredPacks() }
func (m *minimalPackHost) HasActivePins(stem string) bool   { return m.inner.HasActivePins(stem) }
func (m *minimalPackHost) DeferPack(stem string)            { m.inner.DeferPack(stem) }
func (m *minimalPackHost) ClearDeferredPack(stem string)    { m.inner.ClearDeferredPack(stem) }

func (m *minimalPackHost) BumpPackModTime(ctx context.Context, stem string, minTime time.Time) error {
	return m.inner.BumpPackModTime(ctx, stem, minTime)
}

func (m *minimalPackHost) ScanLoose(ctx context.Context) (map[object.ID]time.Time, error) {
	return m.inner.ScanLoose(ctx)
}

func (m *minimalPackHost) WriteLooseObject(ctx context.Context, id object.ID, kind object.Kind, payload []byte, modTime time.Time) error {
	return m.inner.WriteLooseObject(ctx, id, kind, payload, modTime)
}

func (m *minimalPackHost) UpdateLooseAge(ctx context.Context, id object.ID, modTime time.Time) error {
	return m.inner.UpdateLooseAge(ctx, id, modTime)
}

func (m *minimalPackHost) DeleteLoose(ctx context.Context, id object.ID) (string, error) {
	return m.inner.DeleteLoose(ctx, id)
}

type failingAltChecker struct {
	format object.Format
	hasErr error
}

func (f failingAltChecker) Format() object.Format { return f.format }
func (f failingAltChecker) Object(_ context.Context, id object.ID) (object.Object, error) {
	return nil, &object.MissingObjectError{ID: id}
}
func (f failingAltChecker) Has(context.Context, object.ID) (bool, error) { return false, f.hasErr }

type failingAltReaderOnly struct {
	format object.Format
	objErr error
}

func (f failingAltReaderOnly) Format() object.Format { return f.format }
func (f failingAltReaderOnly) Object(context.Context, object.ID) (object.Object, error) {
	return nil, f.objErr
}

var (
	_ repack.PackHost               = (*memPackHost)(nil)
	_ repack.LooseHost              = (*memPackHost)(nil)
	_ repack.PinDeferrer            = (*memPackHost)(nil)
	_ repack.ModTimeBumper          = (*memPackHost)(nil)
	_ repack.PackExporter           = (*memPackHost)(nil)
	_ repack.AlternatesSource       = (*memPackHost)(nil)
	_ shallow.Source                = (*memPackHost)(nil)
	_ repack.PromisorHost           = (*memPackHost)(nil)
	_ repack.DurabilitySyncer       = (*memPackHost)(nil)
	_ repack.InfoPacksSyncer        = (*memPackHost)(nil)
	_ repack.StaleArtifactReclaimer = (*memPackHost)(nil)
	_ repack.MIDXHost               = (*memMIDXHost)(nil)
	_ repack.PackHost               = (*packOnlyHost)(nil)
	_ repack.PackHost               = (*minimalPackHost)(nil)
)
