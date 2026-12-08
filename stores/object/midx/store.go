// Package objmidx implements a multi-pack-index (MIDX v1/v2) store brick.
//
// Pack payload reads and physical verification delegate through narrow
// pack-lookup capability interfaces rather than concrete pack-store types so
// callers can substitute custom pack providers.
package objmidx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
)

var (
	_ object.Formatter        = (*Store)(nil)
	_ object.Checker          = (*Store)(nil)
	_ object.Reader           = (*Store)(nil)
	_ object.PrefixResolver   = (*Store)(nil)
	_ object.Scanner          = (*Store)(nil)
	_ object.StoredSizeReader = (*Store)(nil)
	_ pack.StoredEntrySource  = (*Store)(nil)
	_ midx.ReaderSource       = (*Store)(nil)
	_ repack.MIDXHost         = (*Store)(nil)
)

type (
	// UncoveredDirMeasurement reports local packfiles in a pack directory that are
	// not covered by the active multi-pack-index or incremental MIDX chain.
	UncoveredDirMeasurement struct {
		Count                        int
		UncoveredPackNames           []string
		MIDXIdentity, FallbackReason string
	}
	midxFileStamp struct {
		exists      bool
		size        int64
		modTimeNano int64
		identity    fsio.FileIdentity
		treeDev     uint64
		treeIno     uint64
		hasTreeID   bool
	}
	midxDiskStamp struct {
		single       midxFileStamp
		chain        midxFileStamp
		chainContent string
	}
	midxSnapshot struct {
		single *midx.Decoded
		layers []*midx.Decoded
		stamp  midxDiskStamp
	}
	// Store is a directory- or [filetree.Tree]-backed multi-pack-index store brick.
	Store struct {
		tree            filetree.Tree
		packDir         string
		format          object.Format
		sharedPerm      fsio.SharedPerm
		companionPID    int
		lockTimeout     time.Duration
		minPrefixHexLen int
		packSource      midx.PackSource
		reader          *midx.MultiPackReader
		mu              sync.Mutex
		invalidationGen atomic.Uint64
		snap            atomic.Pointer[midxSnapshot]
	}

	// Options configures a multi-pack-index [Store] opened by [Open] or [OpenTree].
	Options struct {
		SharedPerm      fsio.SharedPerm
		CompanionPID    int
		MinPrefixHexLen int
		LockTimeout     time.Duration
	}
)

// DefaultOptions returns the default [Options] for [Open] and [OpenTree].
func DefaultOptions() Options {
	return Options{}
}

// Open opens a multi-pack-index [Store] over packDir for format and packSource
// (which may be nil for read-only physical verification or [Store.WriteCandidates])
// with opts.
func Open(ctx context.Context, packDir string, format object.Format, packSource midx.PackSource, opts Options) (*Store, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if opts.LockTimeout < 0 {
		return nil, &object.StorageFailureError{Cause: fmt.Errorf("negative LockTimeout %s", opts.LockTimeout)}
	}
	s := &Store{
		packDir:         packDir,
		format:          format,
		sharedPerm:      opts.SharedPerm,
		companionPID:    opts.CompanionPID,
		lockTimeout:     opts.LockTimeout,
		minPrefixHexLen: opts.MinPrefixHexLen,
		packSource:      packSource,
	}
	r, err := midx.NewMultiPackReader(format, midxReaderSource{s: s}, opts.MinPrefixHexLen)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(packDir) == "" {
		return nil, &object.StorageFailureError{Cause: errors.New("empty packDir")}
	}
	s.reader = r
	return s, nil
}

// OpenTree opens a multi-pack-index [Store] over a confined [filetree.Tree]
// without taking Close ownership of tree.
func OpenTree(ctx context.Context, tree filetree.Tree, format object.Format, packSource midx.PackSource, opts Options) (*Store, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if opts.LockTimeout < 0 {
		return nil, &object.StorageFailureError{Cause: fmt.Errorf("negative LockTimeout %s", opts.LockTimeout)}
	}
	s := &Store{
		tree:            tree,
		format:          format,
		sharedPerm:      opts.SharedPerm,
		companionPID:    opts.CompanionPID,
		lockTimeout:     opts.LockTimeout,
		minPrefixHexLen: opts.MinPrefixHexLen,
		packSource:      packSource,
	}
	r, err := midx.NewMultiPackReader(format, midxReaderSource{s: s}, opts.MinPrefixHexLen)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &object.StorageFailureError{Cause: errors.New("nil filetree.Tree in OpenTree")}
	}
	s.reader = r
	return s, nil
}

// PackDir returns the pack directory path when s was opened via [Open], or ""
// when opened via [OpenTree].
func (s *Store) PackDir() string { return s.packDir }

// Format returns the object hash format of s.
func (s *Store) Format() object.Format { return s.format }
func (s *Store) multiPackReader() *midx.MultiPackReader {
	if s == nil {
		return nil
	}
	return s.reader
}

// InvalidateCache clears the cached active MIDX snapshot and reader handle map
// so subsequent reads rediscover on-disk MIDX files.
func (s *Store) InvalidateCache() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.invalidationGen.Add(1)
	s.snap.Store(nil)
	s.mu.Unlock()
	if s.reader != nil {
		s.reader.InvalidateCache()
	}
}

// Refresh invalidates the cached active MIDX snapshot and reloads active MIDX
// metadata from storage using ctx.
func (s *Store) Refresh(ctx context.Context) error {
	if ctx == nil {
		panic("objmidx: nil context.Context is misuse")
	}
	if s == nil {
		return &object.CapabilityUnavailableError{
			Capability: "objmidx.Store",
			Subject:    "objmidx.Store.Refresh",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.InvalidateCache()
	_, err := s.activeMIDXSnapshot(ctx)
	return err
}

type midxReaderSource struct {
	s *Store
}

func (r midxReaderSource) ActiveMIDXLayers(ctx context.Context) ([]*midx.Decoded, error) {
	snap, err := r.s.activeMIDXSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return snap.layers, nil
}

func (r midxReaderSource) MIDXPacks(ctx context.Context) ([]midx.PackHandle, error) {
	return r.s.MIDXPacks(ctx)
}

func (r midxReaderSource) MIDXPackEpoch() uint64 {
	return r.s.MIDXPackEpoch()
}

func (r midxReaderSource) VerifyPackHandle(ctx context.Context, id object.ID, pf midx.PackHandle, attempt int) (bool, error) {
	return r.s.VerifyPackHandle(ctx, id, pf, attempt)
}

func (r midxReaderSource) InvalidateMIDXCache() {
	if r.s == nil {
		return
	}
	r.s.mu.Lock()
	r.s.invalidationGen.Add(1)
	r.s.snap.Store(nil)
	r.s.mu.Unlock()
}

func (r midxReaderSource) RefreshIfMIDXChanged(ctx context.Context) (bool, error) {
	if r.s == nil {
		return false, nil
	}
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	snap := r.s.snap.Load()
	if snap == nil {
		return true, nil
	}
	curStamp, ok, err := r.s.readMIDXDiskStamp(ctx)
	if err != nil {
		return false, err
	}
	if !ok || !curStamp.equal(snap.stamp) {
		r.InvalidateMIDXCache()
		return true, nil
	}
	return false, nil
}

func (r midxReaderSource) RefreshAfterReadFailure(ctx context.Context) error {
	if r.s == nil {
		return nil
	}
	r.s.InvalidateCache()
	if r.s.packSource != nil {
		return r.s.packSource.Rescan(ctx)
	}
	return nil
}

func normIdxName(name string) string  { return pack.TrimStem(name) + ".idx" }
func (s *Store) midxPath() string     { return filepath.Join(s.packDir, "multi-pack-index") }
func (s *Store) midxLockPath() string { return filepath.Join(s.packDir, "multi-pack-index.lock") }
func (s *Store) chainDir() string     { return filepath.Join(s.packDir, "multi-pack-index.d") }
func (s *Store) chainPath() string    { return filepath.Join(s.chainDir(), "multi-pack-index-chain") }
func (s *Store) chainLockPath() string {
	return filepath.Join(s.chainDir(), "multi-pack-index-chain.lock")
}
func midxLayerPath(dir string, id object.ID, ext string) string {
	return filepath.Join(dir, fmt.Sprintf("multi-pack-index-%s.%s", id.String(), ext))
}
func invOpt(field, val, reason string) error {
	return &midx.InvalidOptionsError{Field: field, Value: val, Reason: reason}
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("objmidx: nil context.Context is misuse")
	}
	return ctx.Err()
}

func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (s *Store) readStorageFile(ctx context.Context, path string) ([]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s.tree != nil {
		rel := filepath.ToSlash(path)
		b, err := s.tree.ReadFile(ctx, rel)
		if err != nil {
			if c := filetree.Classify(err); c.Kind == filetree.KindNoEntry || errors.Is(err, os.ErrNotExist) {
				return nil, os.ErrNotExist
			}
			return nil, translateMIDXTreeErr(rel, err)
		}
		return b, nil
	}
	_, b, err := fsio.ReadRegular(path)
	return b, err
}

func (s *Store) storageFileExists(ctx context.Context, path string) (bool, error) {
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	if s.tree != nil {
		rel := filepath.ToSlash(path)
		_, err := s.tree.Lstat(ctx, rel)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, translateMIDXTreeErr(rel, err)
	}
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, &object.StorageFailureError{Location: path, Cause: err}
}

func (s *Store) decodeMIDXFile(ctx context.Context, path string, expectedID object.ID) (*midx.Decoded, error) {
	b, err := s.readStorageFile(ctx, path)
	if err != nil {
		if isContextErr(err) {
			return nil, err
		}
		return nil, &object.CorruptError{Location: path, Detail: err.Error()}
	}
	dec, err := midx.Decode(s.format, b)
	if err != nil {
		return nil, &object.CorruptError{Location: path, Detail: err.Error()}
	}
	if expectedID.IsSet() && dec.Checksum != expectedID {
		return nil, &object.CorruptError{Location: path, Detail: "MIDX layer filename checksum does not match trailer"}
	}
	return dec, nil
}

func (s *Store) loadChainLayers(ctx context.Context, cids []object.ID) ([]*midx.Decoded, error) {
	layers := make([]*midx.Decoded, 0, len(cids))
	for _, cid := range cids {
		dec, err := s.decodeMIDXFile(ctx, midxLayerPath(s.chainDir(), cid, "midx"), cid)
		if err != nil {
			return nil, err
		}
		layers = append(layers, dec)
	}
	return layers, nil
}

// NeedsRetireForPackStems reports separately whether the single-file
// `multi-pack-index` or the incremental `multi-pack-index-chain` references any
// pack stem in retiringPackStems (or fails to decode).
func (s *Store) NeedsRetireForPackStems(retiringPackStems map[string]bool) (needRetire bool, chainReferring bool) {
	if len(retiringPackStems) == 0 {
		return false, false
	}
	ctx := context.Background()
	refers := func(dec *midx.Decoded) bool {
		return slices.ContainsFunc(dec.PackNames, func(pn string) bool { return retiringPackStems[pack.TrimStem(pn)] })
	}
	if data, err := s.readStorageFile(ctx, s.midxPath()); err == nil {
		dec, dErr := midx.Decode(s.format, data)
		needRetire = dErr != nil || refers(dec)
	}
	if chainData, err := s.readStorageFile(ctx, s.chainPath()); err == nil {
		cids, pErr := midx.ParseChain(s.format, chainData)
		layers, lErr := s.loadChainLayers(ctx, cids)
		chainReferring = pErr != nil || lErr != nil || slices.ContainsFunc(layers, refers)
	}
	return needRetire, chainReferring
}

// NeedsRetireForStems reports whether any active single-file or incremental
// MIDX layer references a pack stem in stems, satisfying [repack.MIDXHost].
func (s *Store) NeedsRetireForStems(stems map[string]bool) bool {
	needRetire, chainReferring := s.NeedsRetireForPackStems(stems)
	return needRetire || chainReferring
}

// ActiveLayers returns a copy of the currently active decoded MIDX layers in
// oldest-to-newest order, satisfying [repack.MIDXHost].
func (s *Store) ActiveLayers() []*midx.Decoded {
	if s == nil {
		return nil
	}
	snap, _ := s.activeMIDXSnapshot(context.Background())
	return slices.Clone(snap.layers)
}

// LoadSingleLayer loads a single active MIDX layer from `multi-pack-index` or a
// single-element `multi-pack-index-chain`, rejecting multi-layer chains with
// chainUnsupportedReason.
func (s *Store) LoadSingleLayer(chainUnsupportedReason string) (*midx.Decoded, string, bool, error) {
	ctx := context.Background()
	midxPath := s.midxPath()
	if data, err := s.readStorageFile(ctx, midxPath); err == nil {
		dec, dErr := midx.Decode(s.format, data)
		if dErr != nil {
			return nil, midxPath, false, &object.CorruptError{Location: midxPath, Detail: dErr.Error()}
		}
		return dec, midxPath, true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, midxPath, false, &object.StorageFailureError{Cause: err}
	}
	chainPath := s.chainPath()
	chainData, cErr := s.readStorageFile(ctx, chainPath)
	if errors.Is(cErr, os.ErrNotExist) || (cErr == nil && len(bytes.TrimSpace(chainData)) == 0) {
		return nil, "", false, nil
	}
	if cErr != nil {
		return nil, chainPath, false, &object.StorageFailureError{Cause: cErr}
	}
	cids, pErr := midx.ParseChain(s.format, chainData)
	if pErr != nil {
		return nil, chainPath, false, &object.CorruptError{Location: chainPath, Detail: pErr.Error()}
	}
	if len(cids) == 0 {
		return nil, "", false, nil
	}
	if len(cids) > 1 {
		return nil, chainPath, false, invOpt("IncrementalChain", strconv.Itoa(len(cids)), chainUnsupportedReason)
	}
	layerPath := midxLayerPath(s.chainDir(), cids[0], "midx")
	dec, err := s.decodeMIDXFile(ctx, layerPath, cids[0])
	return dec, layerPath, err == nil, err
}

func (s *Store) statMIDXFile(ctx context.Context, path string) (midxFileStamp, bool, error) {
	if err := checkContext(ctx); err != nil {
		return midxFileStamp{}, false, err
	}
	if s.tree != nil {
		info, err := s.tree.Lstat(ctx, filepath.ToSlash(path))
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
				return midxFileStamp{}, true, nil
			}
			if isContextErr(err) {
				return midxFileStamp{}, false, err
			}
			return midxFileStamp{}, false, nil
		}
		var modNano int64
		if info.HasModTime {
			modNano = info.ModTime.UnixNano()
		}
		return midxFileStamp{
			exists:      true,
			size:        int64(info.Size),
			modTimeNano: modNano,
			treeDev:     info.DeviceID,
			treeIno:     info.Inode,
			hasTreeID:   info.HasIdentity,
		}, true, nil
	}
	fi, id, err := fsio.StatWithIdentity(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return midxFileStamp{}, true, nil
		}
		return midxFileStamp{}, false, nil
	}
	return midxFileStamp{
		exists:      true,
		size:        fi.Size(),
		modTimeNano: fi.ModTime().UnixNano(),
		identity:    id,
	}, true, nil
}

func (s *Store) readMIDXDiskStamp(ctx context.Context) (midxDiskStamp, bool, error) {
	single, ok, err := s.statMIDXFile(ctx, s.midxPath())
	if err != nil || !ok {
		return midxDiskStamp{}, ok, err
	}
	if single.exists {
		return midxDiskStamp{single: single}, true, nil
	}
	chain, ok, err := s.statMIDXFile(ctx, s.chainPath())
	if err != nil || !ok {
		return midxDiskStamp{}, ok, err
	}
	var chainContent string
	if chain.exists && !chain.identity.Valid() && !chain.hasTreeID && chain.size <= 4096 {
		if raw, rErr := s.readStorageFile(ctx, s.chainPath()); rErr == nil {
			chainContent = string(raw)
		} else if isContextErr(rErr) {
			return midxDiskStamp{}, false, rErr
		}
	}
	return midxDiskStamp{chain: chain, chainContent: chainContent}, true, nil
}

func (a midxFileStamp) equal(b midxFileStamp) bool {
	if a.exists != b.exists ||
		a.size != b.size ||
		a.modTimeNano != b.modTimeNano ||
		a.hasTreeID != b.hasTreeID ||
		a.treeDev != b.treeDev ||
		a.treeIno != b.treeIno ||
		a.identity.Valid() != b.identity.Valid() {
		return false
	}
	if a.identity.Valid() && !a.identity.SameAs(b.identity) {
		return false
	}
	return true
}

func (a midxDiskStamp) equal(b midxDiskStamp) bool {
	return a.single.equal(b.single) &&
		a.chain.equal(b.chain) &&
		a.chainContent == b.chainContent
}

func (s *Store) storeSnapshotIfCurrent(genBefore uint64, snap *midxSnapshot) {
	s.mu.Lock()
	if s.invalidationGen.Load() == genBefore {
		s.snap.Store(snap)
	}
	s.mu.Unlock()
}

func (s *Store) activeMIDXSnapshot(ctx context.Context) (*midxSnapshot, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if snap := s.snap.Load(); snap != nil {
		return snap, nil
	}
	genBefore := s.invalidationGen.Load()
	preStamp, _, sErr := s.readMIDXDiskStamp(ctx)
	if sErr != nil {
		return nil, sErr
	}

	data, err := s.readStorageFile(ctx, s.midxPath())
	if err == nil {
		dec, dErr := midx.Decode(s.format, data)
		if dErr == nil {
			snap := &midxSnapshot{single: dec, layers: []*midx.Decoded{dec}, stamp: preStamp}
			s.storeSnapshotIfCurrent(genBefore, snap)
			return snap, nil
		}
		empty := &midxSnapshot{stamp: preStamp}
		s.storeSnapshotIfCurrent(genBefore, empty)
		return empty, nil
	}
	if isContextErr(err) {
		return nil, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return &midxSnapshot{}, nil
	}

	chainData, cErr := s.readStorageFile(ctx, s.chainPath())
	if cErr != nil {
		if isContextErr(cErr) {
			return nil, cErr
		}
		empty := &midxSnapshot{stamp: preStamp}
		if errors.Is(cErr, os.ErrNotExist) {
			s.storeSnapshotIfCurrent(genBefore, empty)
		}
		return empty, nil
	}
	layerIDs, pErr := midx.ParseChain(s.format, chainData)
	if pErr != nil || len(layerIDs) == 0 {
		empty := &midxSnapshot{stamp: preStamp}
		s.storeSnapshotIfCurrent(genBefore, empty)
		return empty, nil
	}
	var layers []*midx.Decoded
	for i, id := range layerIDs {
		lp := midxLayerPath(s.chainDir(), id, "midx")
		raw, rErr := s.readStorageFile(ctx, lp)
		if rErr != nil {
			if isContextErr(rErr) {
				return nil, rErr
			}
			if !errors.Is(rErr, os.ErrNotExist) {
				// Transient storage read failure: return valid prefix loaded so far without caching.
				return &midxSnapshot{layers: layers}, nil
			}
			if i == 0 {
				empty := &midxSnapshot{stamp: preStamp}
				s.storeSnapshotIfCurrent(genBefore, empty)
				return empty, nil
			}
			break
		}
		dec, dErr := midx.Decode(s.format, raw)
		if dErr != nil || dec.Checksum != id {
			if i == 0 {
				empty := &midxSnapshot{stamp: preStamp}
				s.storeSnapshotIfCurrent(genBefore, empty)
				return empty, nil
			}
			break
		}
		layers = append(layers, dec)
	}
	snap := &midxSnapshot{layers: layers, stamp: preStamp}
	s.storeSnapshotIfCurrent(genBefore, snap)
	return snap, nil
}

// ActiveMIDX returns the cached active single-file MIDX or a copy of the
// incremental chain layers, loading from storage on first access or after
// [Store.InvalidateCache], [Store.Refresh], write, or retirement.
func (s *Store) ActiveMIDX() (*midx.Decoded, []*midx.Decoded) {
	if s == nil {
		return nil, nil
	}
	snap, _ := s.activeMIDXSnapshot(context.Background())
	if snap.single != nil {
		return snap.single, nil
	}
	return nil, slices.Clone(snap.layers)
}

// ActiveMIDXLayers returns a copy of the currently active decoded MIDX layers
// in oldest-to-newest order, honoring ctx cancellation.
func (s *Store) ActiveMIDXLayers(ctx context.Context) ([]*midx.Decoded, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	snap, err := s.activeMIDXSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return slices.Clone(snap.layers), nil
}

// MIDXPacks returns the candidate pack handles from s's configured
// [midx.PackSource], satisfying [midx.ReaderSource].
func (s *Store) MIDXPacks(ctx context.Context) ([]midx.PackHandle, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s.packSource == nil {
		return nil, nil
	}
	return s.packSource.MIDXPacks(), nil
}

// MIDXPackEpoch delegates to s's configured [midx.PackSource] when it implements
// [midx.PackEpochSource], returning 0 otherwise.
func (s *Store) MIDXPackEpoch() uint64 {
	if s == nil || s.packSource == nil {
		return 0
	}
	if ep, ok := s.packSource.(midx.PackEpochSource); ok {
		return ep.MIDXPackEpoch()
	}
	return 0
}

// VerifyPackHandle validates a resolved pack handle during MIDX lookup,
// satisfying [midx.ReaderSource].
func (s *Store) VerifyPackHandle(ctx context.Context, _ object.ID, _ midx.PackHandle, _ int) (bool, error) {
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// Has reports whether id is indexed by the active MIDX and present in its
// selected packfile.
func (s *Store) Has(ctx context.Context, id object.ID) (bool, error) {
	return s.multiPackReader().Has(ctx, id)
}

// ReadHeader reads only the resolved [object.Kind] and declared uncompressed
// byte size for id via the active multi-pack-index.
func (s *Store) ReadHeader(ctx context.Context, id object.ID) (object.Kind, uint64, error) {
	return s.multiPackReader().ReadHeader(ctx, id)
}

// OpenObjectSized opens id's payload stream and returns its resolved
// [object.Kind] and declared uncompressed byte size via the active
// multi-pack-index in a single lookup.
func (s *Store) OpenObjectSized(ctx context.Context, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	return s.multiPackReader().OpenObjectSized(ctx, id)
}

// Object reads id via the active multi-pack-index and binds s as the object's reader.
func (s *Store) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := s.multiPackReader().Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, s), nil
}

// ResolvePrefix resolves an unambiguous hexadecimal object ID prefix across
// active MIDX layers.
func (s *Store) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return s.multiPackReader().ResolvePrefix(ctx, hexPrefix)
}

// Each invokes fn for every distinct object ID in active MIDX layers in sorted order.
func (s *Store) Each(ctx context.Context, fn func(object.ID) error) error {
	return s.multiPackReader().Each(ctx, fn)
}

// ReadStoredEntry opens a raw pack-reusable stored entry for id via the active
// multi-pack-index, satisfying [pack.StoredEntrySource].
func (s *Store) ReadStoredEntry(ctx context.Context, id object.ID) (pack.StoredEntry, bool, error) {
	return s.multiPackReader().ReadStoredEntry(ctx, id)
}

// StoredSize returns the exact on-disk byte span of id's pack entry in the
// MIDX-selected packfile.
func (s *Store) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	return s.multiPackReader().StoredSize(ctx, id)
}

// MeasureUncovered counts local packs outside active MIDX/chain coverage,
// consulting the configured [midx.PackSource] when present and falling back to
// [Store.MeasureUncoveredDir] otherwise.
func (s *Store) MeasureUncovered(ctx context.Context) (UncoveredDirMeasurement, error) {
	if err := checkContext(ctx); err != nil {
		return UncoveredDirMeasurement{}, err
	}
	ps := s.packSource
	if ps == nil {
		return s.MeasureUncoveredDir(ctx)
	}
	if err := ps.Rescan(ctx); err != nil {
		return UncoveredDirMeasurement{}, err
	}
	handles := ps.MIDXPacks()
	if s.packDir != "" && len(handles) == 0 {
		if _, stErr := os.Stat(s.packDir); errors.Is(stErr, os.ErrNotExist) {
			return UncoveredDirMeasurement{FallbackReason: "no pack directory"}, nil
		} else if stErr != nil {
			return UncoveredDirMeasurement{}, &object.StorageFailureError{Cause: stErr}
		}
	}
	allPacks := make([]string, 0, len(handles))
	for _, h := range handles {
		allPacks = append(allPacks, pack.TrimStem(h.Name())+".pack")
	}
	slices.Sort(allPacks)
	return s.measureUncoveredPacks(ctx, allPacks)
}

// MeasureUncoveredDir scans the pack directory directly to count `.pack`/`.idx`
// pairs outside active MIDX/chain coverage without requiring a [midx.PackSource].
func (s *Store) MeasureUncoveredDir(ctx context.Context) (UncoveredDirMeasurement, error) {
	if err := checkContext(ctx); err != nil {
		return UncoveredDirMeasurement{}, err
	}
	var allPacks []string
	if s.tree != nil {
		entries, err := s.tree.ReadDir(ctx, "")
		if err != nil {
			if c := filetree.Classify(err); c.Kind == filetree.KindNoEntry || errors.Is(err, os.ErrNotExist) {
				return UncoveredDirMeasurement{FallbackReason: "no pack directory"}, nil
			}
			return UncoveredDirMeasurement{}, translateMIDXTreeErr("", err)
		}
		for _, e := range entries {
			if e.Kind == filetree.KindDirectory {
				continue
			}
			if stem, ok := pack.ParseListedIdxFilename(s.format, e.Name, true); ok {
				if _, pErr := s.tree.Lstat(ctx, stem+".pack"); pErr == nil {
					allPacks = append(allPacks, stem+".pack")
				} else if c := filetree.Classify(pErr); c.Kind == filetree.KindCanceled {
					return UncoveredDirMeasurement{}, c.Cause
				}
			}
		}
	} else {
		entries, err := os.ReadDir(s.packDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return UncoveredDirMeasurement{FallbackReason: "no pack directory"}, nil
			}
			return UncoveredDirMeasurement{}, &object.StorageFailureError{Cause: err}
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if stem, ok := pack.ParseListedIdxFilename(s.format, e.Name(), true); ok {
				if _, pErr := os.Stat(filepath.Join(s.packDir, stem+".pack")); pErr == nil {
					allPacks = append(allPacks, stem+".pack")
				}
			}
		}
	}
	slices.Sort(allPacks)
	return s.measureUncoveredPacks(ctx, allPacks)
}

func (s *Store) measureUncoveredPacks(ctx context.Context, allPacks []string) (UncoveredDirMeasurement, error) {
	if err := checkContext(ctx); err != nil {
		return UncoveredDirMeasurement{}, err
	}
	coveredStems := make(map[string]bool)
	var midxIdentity, fallbackReason string
	record := func(dec *midx.Decoded) {
		midxIdentity = dec.Checksum.String()
		for _, pn := range dec.PackNames {
			coveredStems[pack.TrimStem(pn)] = true
		}
	}
	if data, rErr := s.readStorageFile(ctx, s.midxPath()); rErr == nil {
		if dec, dErr := midx.Decode(s.format, data); dErr != nil {
			fallbackReason = dErr.Error()
		} else {
			record(dec)
		}
	} else if isContextErr(rErr) {
		return UncoveredDirMeasurement{}, rErr
	} else if chainData, cErr := s.readStorageFile(ctx, s.chainPath()); cErr == nil && len(bytes.TrimSpace(chainData)) > 0 {
		if cids, pErr := midx.ParseChain(s.format, chainData); pErr != nil {
			fallbackReason = pErr.Error()
		} else {
			for _, cid := range cids {
				dec, lErr := s.decodeMIDXFile(ctx, midxLayerPath(s.chainDir(), cid, "midx"), cid)
				if lErr != nil {
					if isContextErr(lErr) {
						return UncoveredDirMeasurement{}, lErr
					}
					fallbackReason = lErr.Error()
					break
				}
				record(dec)
			}
		}
	} else if isContextErr(cErr) {
		return UncoveredDirMeasurement{}, cErr
	} else {
		fallbackReason = "multi-pack-index absent"
	}
	var uncovered []string
	for _, packName := range allPacks {
		if !coveredStems[pack.TrimStem(packName)] {
			uncovered = append(uncovered, packName)
		}
	}
	return UncoveredDirMeasurement{Count: len(uncovered), UncoveredPackNames: uncovered, MIDXIdentity: midxIdentity, FallbackReason: fallbackReason}, nil
}
