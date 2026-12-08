// Package objpack implements a pack-backed object.Store brick over one or more
// indexed Git packfiles (.pack + .idx + optional .rev, .mtimes, .bitmap, .keep, and .promisor sidecars).
package objpack

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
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
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
)

const (
	maxDeltaChainDepth = 500
	packClosingBit     = int64(1) << 62
)

type (
	packCloseState struct {
		once       sync.Once
		err        error
		useState   atomic.Int64 // bit 62 = closing requested; low bits = active handle retainers
		wiredStore atomic.Pointer[Store]
	}
	packPromisedCache struct {
		mu    sync.Mutex
		links map[object.ID]object.ID
	}
	osFileMeta struct {
		present bool
		id      fsio.FileIdentity
		size    int64
		modTime time.Time
	}
	// Packfile represents an opened `.pack`/`.idx` pair and its optional `.rev`,
	// `.mtimes`, `.bitmap`, `.keep`, and `.promisor` sidecars.
	Packfile struct {
		name, packPath, idxPath, revPath, mtimesPath, bitmapPath, keepPath, promisorPath string
		format                                                                           object.Format
		tree                                                                             filetree.Reader
		file                                                                             *os.File
		packMeta, idxMeta, revMeta, mtimesMeta                                           osFileMeta
		packEntry, idxEntry, revEntry, mtimesEntry                                       *filetree.EntryInfo
		packSize                                                                         uint64
		idxBytes                                                                         []byte
		idx                                                                              *pack.Index
		indexed                                                                          *pack.IndexedPack
		nextOffset                                                                       []uint64
		mtimes                                                                           []uint32
		keep, promisor, revLoaded                                                        bool
		createdAt, idxMod                                                                time.Time
		closeState                                                                       *packCloseState
		promisedCache                                                                    *packPromisedCache
	}
	// PackfileOptions configures opening an individual [Packfile].
	PackfileOptions struct {
		ReadReverseIndex, IgnoreCorruptRev, RequirePackForIdx, Keep, Promisor bool
		Mtimes                                                                []uint32
		CreatedAt                                                             time.Time
	}
	// Store is a directory- or [filetree.Tree]-backed `.pack`/`.idx` object store brick.
	Store struct {
		format                                                                           object.Format
		tree                                                                             filetree.Tree
		packDir                                                                          string
		clock                                                                            object.Clock
		minPrefixHexLen                                                                  int
		readReverseIndex, writeReverseIndex, ignoreCorruptRev, requirePack, lexicalOrder bool
		indexVersion, packLocksTaken                                                     int
		sharedPerm                                                                       fsio.SharedPerm
		pins                                                                             *PackPinRegistry
		lockFile, unlockFile                                                             func(*os.File) error
		syncDir                                                                          func(string) error
		onChange, onPackRemoved                                                          func()
		scanMu                                                                           sync.Mutex
		mu                                                                               sync.RWMutex
		closed                                                                           bool
		packs                                                                            []*Packfile
		midxHandles                                                                      atomic.Pointer[[]midx.PackHandle]
		midxEpoch                                                                        atomic.Uint64
		retired                                                                          map[string]*Packfile
		baseRead                                                                         object.Reader
		packLocks                                                                        map[string]*sync.Mutex
	}
	// Options configures opening a packfile [Store].
	Options struct {
		Clock                                                                                  object.Clock
		MinPrefixHexLen                                                                        int
		ReadReverseIndex, WriteReverseIndex, IgnoreCorruptRev, RequirePackForIdx, LexicalOrder bool
		IndexVersion                                                                           int
		BaseReader                                                                             object.Reader
		// Pins optionally supplies a shared or externally observed PackPinRegistry.
		// When nil, the store allocates a private PackPinRegistry.
		Pins                          *PackPinRegistry
		SharedPerm                    fsio.SharedPerm
		LockFileExclusive, UnlockFile func(*os.File) error
		OnChange                      func()
		// OnPackRemoved optionally runs whenever Rescan or pack retirement delists
		// one or more previously active packfiles from the store.
		OnPackRemoved func()
	}
	// PackMeasurement reports the threshold-free count and sorted filenames of
	// local non-.keep packs (including cruft and promisor packs).
	PackMeasurement struct {
		Count     int
		PackNames []string
	}
	midxPackHandle struct {
		s  *Store
		pf *Packfile
	}
)

var (
	_ object.Store               = (*Store)(nil)
	_ object.Formatter           = (*Store)(nil)
	_ object.Checker             = (*Store)(nil)
	_ object.Reader              = (*Store)(nil)
	_ object.PrefixResolver      = (*Store)(nil)
	_ object.Scanner             = (*Store)(nil)
	_ object.Persister           = (*Store)(nil)
	_ object.StoredSizeReader    = (*Store)(nil)
	_ pack.StoredEntrySource     = (*Store)(nil)
	_ pack.ChunkSource           = (*Store)(nil)
	_ pack.PackStreamPublisher   = (*Store)(nil)
	_ promisor.Source            = (*Store)(nil)
	_ promisor.Checker           = (*Store)(nil)
	_ midx.PackSource            = (*Store)(nil)
	_ midx.PackEpochSource       = (*Store)(nil)
	_ midx.CandidatePackSource   = (*Store)(nil)
	_ repack.PackBrick           = (*Store)(nil)
	_ repack.PinDeferrer         = (*Store)(nil)
	_ repack.ModTimeBumper       = (*Store)(nil)
	_ repack.PackExporter        = (*Store)(nil)
	_ midx.PackHandle            = (*midxPackHandle)(nil)
	_ midx.StoredEntryPackHandle = (*midxPackHandle)(nil)
	_ midx.StoredSizePackHandle  = (*midxPackHandle)(nil)
)

func statOSFileMeta(path string) (osFileMeta, os.FileInfo, error) {
	fi, id, err := fsio.StatWithIdentity(path)
	if err != nil {
		return osFileMeta{}, nil, err
	}
	return osFileMeta{present: true, id: id, size: fi.Size(), modTime: fi.ModTime()}, fi, nil
}

func sameOSFileMeta(a, b osFileMeta) bool {
	if !a.present || !b.present {
		return !a.present && !b.present
	}
	return a.id.SameAs(b.id) && a.size == b.size && a.modTime.Equal(b.modTime)
}

func sameOptionalEntryInfo(a, b *filetree.EntryInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if !a.HasIdentity || !b.HasIdentity || !filetree.SameFile(*a, *b) {
		return false
	}
	if a.Kind != b.Kind || a.Size != b.Size {
		return false
	}
	if a.HasModTime != b.HasModTime || (a.HasModTime && !a.ModTime.Equal(b.ModTime)) {
		return false
	}
	if a.HasChangeTime != b.HasChangeTime || (a.HasChangeTime && !a.ChangeTime.Equal(b.ChangeTime)) {
		return false
	}
	return true
}

var errPackStoreClosed = fmt.Errorf("objpack: store closed: %w", os.ErrClosed)

func removePackHostFile(path string) (removed bool, err error) {
	_, id, stErr := fsio.LstatWithIdentity(path)
	if stErr != nil {
		if errors.Is(stErr, os.ErrNotExist) {
			return false, nil
		}
		return false, stErr
	}
	if rmErr := fsio.UnlinkOwnedOpenFile(path, nil, id); rmErr != nil {
		return false, rmErr
	}
	return true, nil
}

func readFullAt(ctx context.Context, ra io.ReaderAt, buf []byte, off int64) error {
	rac, hasCtx := ra.(pack.ReaderAtContext)
	for got := 0; got < len(buf); {
		if err := checkContext(ctx); err != nil {
			return err
		}
		var (
			n   int
			err error
		)
		if hasCtx {
			n, err = rac.ReadAtContext(ctx, buf[got:], off+int64(got))
		} else {
			n, err = ra.ReadAt(buf[got:], off+int64(got))
		}
		if n < 0 || n > len(buf)-got {
			return &object.InvalidContentReadError{Count: n, BufferSize: len(buf) - got}
		}
		got += n
		if got == len(buf) {
			return nil
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

// DefaultPackfileOptions returns the default PackfileOptions with reverse-index loading enabled.
func DefaultPackfileOptions() PackfileOptions {
	return PackfileOptions{ReadReverseIndex: true}
}

// DefaultOptions returns the default Store Options with reverse-index loading enabled and index version 2.
func DefaultOptions() Options {
	return Options{
		ReadReverseIndex: true,
		IndexVersion:     2,
	}
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	return ctx.Err()
}

func attachPackErrorLocation(err error, loc string, subj object.PhysicalSubjectKind) error {
	if err == nil {
		return nil
	}
	var ipe *pack.InvalidError
	if errors.As(err, &ipe) && ipe != nil && (ipe.Location == "" || ipe.Subject == object.PhysicalSubjectUnset) {
		cp := *ipe
		if cp.Location == "" {
			cp.Location = loc
		}
		if cp.Subject == object.PhysicalSubjectUnset {
			cp.Subject = subj
		}
		return &cp
	}
	var ce *object.CorruptError
	if errors.As(err, &ce) && ce != nil && (ce.Location == "" || ce.Subject == object.PhysicalSubjectUnset) {
		cp := *ce
		if cp.Location == "" {
			cp.Location = loc
		}
		if cp.Subject == object.PhysicalSubjectUnset {
			cp.Subject = subj
		}
		return &cp
	}
	return err
}

// OpenPackfile opens a packfile and its index from host paths with opts.
func OpenPackfile(ctx context.Context, packPath, idxPath string, format object.Format, opts PackfileOptions) (*Packfile, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	idxMeta, idxStat, err := statOSFileMeta(idxPath)
	if err != nil {
		return nil, &object.StorageFailureError{Location: idxPath, Subject: object.PhysicalSubjectPackIndex, Cause: err}
	}
	_, idxBytes, err := fsio.ReadNonDir(idxPath)
	if err != nil {
		return nil, &object.StorageFailureError{Location: idxPath, Subject: object.PhysicalSubjectPackIndex, Cause: err}
	}
	idx, err := pack.DecodeIndexEntries(format, idxBytes)
	if err != nil {
		return nil, attachPackErrorLocation(err, idxPath, object.PhysicalSubjectPackIndex)
	}
	f, err := fsio.OpenSharedRead(packPath)
	if err != nil {
		return nil, &object.StorageFailureError{Location: packPath, Subject: object.PhysicalSubjectPackData, Cause: err}
	}
	fail := func(err error) (*Packfile, error) { _ = f.Close(); return nil, err }
	packStat, packID, err := fsio.StatFileWithIdentity(f)
	if err != nil {
		return fail(&object.StorageFailureError{Location: packPath, Subject: object.PhysicalSubjectPackData, Cause: err})
	}
	packMeta := osFileMeta{present: true, id: packID, size: packStat.Size(), modTime: packStat.ModTime()}
	packSize, rawSize := uint64(packStat.Size()), uint64(format.RawSize())
	if packSize < 12+rawSize {
		return fail(&pack.InvalidError{Location: packPath, Subject: object.PhysicalSubjectPackData, Offset: packSize, Reason: "packfile shorter than header and trailer"})
	}
	var hdr [12]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		return fail(&object.StorageFailureError{Location: packPath, Subject: object.PhysicalSubjectPackData, Cause: err})
	}
	_, numEntries, err := pack.DecodeHeader(hdr[:])
	if err != nil {
		return fail(attachPackErrorLocation(err, packPath, object.PhysicalSubjectPackData))
	}
	idxCount := idx.Count()
	if int(numEntries) != idxCount {
		return fail(&pack.InvalidError{Location: packPath, Subject: object.PhysicalSubjectPackData, Offset: 8, Reason: fmt.Sprintf("pack header entry count %d does not match index entry count %d", numEntries, idxCount)})
	}
	trailerBuf, trailerOff := make([]byte, rawSize), packSize-rawSize
	if _, err := f.ReadAt(trailerBuf, int64(trailerOff)); err != nil {
		return fail(&object.StorageFailureError{Location: packPath, Subject: object.PhysicalSubjectPackData, Cause: err})
	}
	if trailerID, err := object.IDFromRawBytes(format, trailerBuf); err != nil || trailerID != idx.PackChecksum {
		return fail(&pack.InvalidError{Location: packPath, Subject: object.PhysicalSubjectPackData, Offset: trailerOff, Reason: "pack trailer checksum does not match index pack checksum"})
	}
	base := strings.TrimSuffix(packPath, ".pack")
	revPath, mtimesPath, bitmapPath, keepPath, promisorPath, revLoaded := base+".rev", base+".mtimes", base+".bitmap", base+".keep", base+".promisor", false
	var revMeta, mtimesMeta osFileMeta
	if opts.ReadReverseIndex {
		revMeta, _, _ = statOSFileMeta(revPath)
		if _, revBytes, rErr := fsio.ReadNonDir(revPath); rErr == nil {
			if revOrder, dErr := pack.DecodeReverseIndex(idx, revBytes); dErr == nil {
				idx.OffsetOrder, revLoaded = revOrder, true
			} else if !opts.IgnoreCorruptRev {
				return fail(attachPackErrorLocation(dErr, revPath, object.PhysicalSubjectReverseIndex))
			}
		} else if !errors.Is(rErr, os.ErrNotExist) {
			return fail(&object.StorageFailureError{Location: revPath, Subject: object.PhysicalSubjectReverseIndex, Cause: rErr})
		}
	}
	if !revLoaded {
		idx.PopulateOffsetOrder()
	}
	for i := range idxCount {
		e := idx.Entry(i)
		if e.Offset < 12 || e.Offset >= trailerOff {
			return fail(&pack.InvalidError{ID: e.ID, Location: idxPath, Subject: object.PhysicalSubjectPackIndex, Offset: e.Offset, Reason: "index entry offset out of pack data bounds"})
		}
	}
	nextOffset, err := pack.BuildNextOffsetTable(idx, trailerOff, idxPath)
	if err != nil {
		return fail(attachPackErrorLocation(err, idxPath, object.PhysicalSubjectPackIndex))
	}
	mtimesMeta, _, _ = statOSFileMeta(mtimesPath)
	var mtimes []uint32
	if _, mtBytes, mErr := fsio.ReadNonDir(mtimesPath); mErr == nil {
		if mtimes, err = pack.DecodeMtimes(idx, mtBytes); err != nil {
			return fail(attachPackErrorLocation(err, mtimesPath, object.PhysicalSubjectCruftTimes))
		}
	} else if !errors.Is(mErr, os.ErrNotExist) {
		return fail(&object.StorageFailureError{Location: mtimesPath, Subject: object.PhysicalSubjectCruftTimes, Cause: mErr})
	} else if len(opts.Mtimes) == idxCount {
		mtimes = slices.Clone(opts.Mtimes)
	}
	_, keepErr := os.Stat(keepPath)
	_, promErr := os.Stat(promisorPath)
	name := filepath.Base(base)
	ipOpts := pack.DefaultIndexedPackOptions()
	ipOpts.Closer = f
	ipOpts.PackName = name
	ipOpts.DeltaChainDepthLimit = maxDeltaChainDepth
	indexed, err := pack.OpenIndexedPack(f, int64(packSize), idx, ipOpts)
	if err != nil {
		return fail(attachPackErrorLocation(err, packPath, object.PhysicalSubjectPackData))
	}
	return &Packfile{
		name: name, packPath: packPath, idxPath: idxPath, revPath: revPath, mtimesPath: mtimesPath, bitmapPath: bitmapPath, keepPath: keepPath, promisorPath: promisorPath,
		format: format, file: f, packMeta: packMeta, idxMeta: idxMeta, revMeta: revMeta, mtimesMeta: mtimesMeta, packSize: packSize, idxBytes: idxBytes,
		idx: idx, indexed: indexed, nextOffset: nextOffset, mtimes: mtimes, keep: opts.Keep || (keepErr == nil), promisor: opts.Promisor || (promErr == nil),
		revLoaded: revLoaded, createdAt: cmp.Or(opts.CreatedAt, packStat.ModTime()), idxMod: idxStat.ModTime(),
		closeState: &packCloseState{}, promisedCache: &packPromisedCache{},
	}, nil
}

func (p *Packfile) statPack(ctx context.Context) (time.Time, error) {
	if p == nil {
		return time.Time{}, os.ErrNotExist
	}
	if p.tree != nil {
		info, err := p.tree.Lstat(ctx, p.packPath)
		if errors.Is(err, filetree.ErrNoEntry) {
			return time.Time{}, os.ErrNotExist
		}
		if err != nil {
			return time.Time{}, err
		}
		return info.ModTime, nil
	}
	fi, err := os.Stat(p.packPath)
	if err != nil {
		return time.Time{}, err
	}
	return fi.ModTime(), nil
}

func mapTreePackErr(loc string, subj object.PhysicalSubjectKind, err error) error {
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindOutsideRoot:
		return &object.StorageFailureError{Location: loc, Subject: subj, Cause: err}
	case filetree.KindNoEntry:
		cause := cmp.Or(c.CombinedCause(), errors.New(err.Error()))
		return &object.StorageFailureError{Location: loc, Subject: subj, Cause: errors.Join(cause, os.ErrNotExist)}
	default:
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{Location: loc, Subject: subj, Cause: c.CleanupErr, PriorCause: c.PriorErr}
		}
		return &object.StorageFailureError{Location: loc, Subject: subj, Cause: cmp.Or(c.CombinedCause(), errors.New(err.Error()))}
	}
}

// OpenTreePackfile opens a packfile and its index from a confined
// [filetree.Reader] with opts. When [filetree.Reader.Open] returns an
// [io.ReaderAt] (including [filetree.OSTree] and [filetree.MemTree]), the pack
// file is read on demand without buffering its full bytes in memory.
func OpenTreePackfile(ctx context.Context, tree filetree.Reader, packPath, idxPath string, format object.Format, opts PackfileOptions) (*Packfile, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if tree == nil {
		return nil, &object.StorageFailureError{Cause: errors.New("nil filetree.Reader in OpenTreePackfile")}
	}
	idxStat, err := tree.Lstat(ctx, idxPath)
	if err != nil {
		return nil, mapTreePackErr(idxPath, object.PhysicalSubjectPackIndex, err)
	}
	idxBytes, err := tree.ReadFile(ctx, idxPath)
	if err != nil {
		return nil, mapTreePackErr(idxPath, object.PhysicalSubjectPackIndex, err)
	}
	idx, err := pack.DecodeIndexEntries(format, idxBytes)
	if err != nil {
		return nil, attachPackErrorLocation(err, idxPath, object.PhysicalSubjectPackIndex)
	}
	packStat, err := tree.Lstat(ctx, packPath)
	if err != nil {
		return nil, mapTreePackErr(packPath, object.PhysicalSubjectPackData, err)
	}
	rc, err := tree.Open(ctx, packPath)
	if err != nil {
		return nil, mapTreePackErr(packPath, object.PhysicalSubjectPackData, err)
	}
	var (
		packR    io.ReaderAt
		packSize uint64
		closer   io.Closer
	)
	fail := func(err error) (*Packfile, error) {
		if closer != nil {
			_ = closer.Close()
		}
		return nil, err
	}
	if ra, ok := rc.(io.ReaderAt); ok {
		packR, closer = ra, rc
		if st, ok := rc.(interface{ Stat() (os.FileInfo, error) }); ok {
			fi, sErr := st.Stat()
			if sErr != nil {
				return fail(mapTreePackErr(packPath, object.PhysicalSubjectPackData, sErr))
			}
			if fi.Size() < 0 {
				return fail(&pack.InvalidError{Location: packPath, Subject: object.PhysicalSubjectPackData, Reason: "negative packfile size"})
			}
			packSize = uint64(fi.Size())
		} else if sz, ok := rc.(interface{ Size() int64 }); ok {
			n := sz.Size()
			if n < 0 {
				return fail(&pack.InvalidError{Location: packPath, Subject: object.PhysicalSubjectPackData, Reason: "negative packfile size"})
			}
			packSize = uint64(n)
		} else {
			packSize = packStat.Size
		}
	} else {
		packBytes, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil {
			return nil, mapTreePackErr(packPath, object.PhysicalSubjectPackData, rErr)
		}
		packR, packSize = bytes.NewReader(packBytes), uint64(len(packBytes))
	}
	rawSize := uint64(format.RawSize())
	if packSize > math.MaxInt64 {
		return fail(&pack.InvalidError{Location: packPath, Subject: object.PhysicalSubjectPackData, Offset: packSize, Reason: "packfile size exceeds int64 range"})
	}
	if packSize < 12+rawSize {
		return fail(&pack.InvalidError{Location: packPath, Subject: object.PhysicalSubjectPackData, Offset: packSize, Reason: "packfile shorter than header and trailer"})
	}
	var hdr [12]byte
	if err := readFullAt(ctx, packR, hdr[:], 0); err != nil {
		return fail(mapTreePackErr(packPath, object.PhysicalSubjectPackData, err))
	}
	_, numEntries, err := pack.DecodeHeader(hdr[:])
	if err != nil {
		return fail(attachPackErrorLocation(err, packPath, object.PhysicalSubjectPackData))
	}
	idxCount := idx.Count()
	if int(numEntries) != idxCount {
		return fail(&pack.InvalidError{Location: packPath, Subject: object.PhysicalSubjectPackData, Offset: 8, Reason: fmt.Sprintf("pack header entry count %d does not match index entry count %d", numEntries, idxCount)})
	}
	trailerBuf, trailerOff := make([]byte, rawSize), packSize-rawSize
	if err := readFullAt(ctx, packR, trailerBuf, int64(trailerOff)); err != nil {
		return fail(mapTreePackErr(packPath, object.PhysicalSubjectPackData, err))
	}
	if trailerID, err := object.IDFromRawBytes(format, trailerBuf); err != nil || trailerID != idx.PackChecksum {
		return fail(&pack.InvalidError{Location: packPath, Subject: object.PhysicalSubjectPackData, Offset: trailerOff, Reason: "pack trailer checksum does not match index pack checksum"})
	}
	base := strings.TrimSuffix(packPath, ".pack")
	revPath, mtimesPath, bitmapPath, keepPath, promisorPath, revLoaded := base+".rev", base+".mtimes", base+".bitmap", base+".keep", base+".promisor", false
	var revEntry, mtimesEntry *filetree.EntryInfo
	if opts.ReadReverseIndex {
		revInfo, revStatErr := tree.Lstat(ctx, revPath)
		if revBytes, rErr := tree.ReadFile(ctx, revPath); rErr == nil {
			if revStatErr == nil {
				revCopy := revInfo
				revEntry = &revCopy
			}
			if revOrder, dErr := pack.DecodeReverseIndex(idx, revBytes); dErr == nil {
				idx.OffsetOrder, revLoaded = revOrder, true
			} else if !opts.IgnoreCorruptRev {
				return fail(attachPackErrorLocation(dErr, revPath, object.PhysicalSubjectReverseIndex))
			}
		} else if !errors.Is(rErr, filetree.ErrNoEntry) && !errors.Is(rErr, os.ErrNotExist) {
			return fail(mapTreePackErr(revPath, object.PhysicalSubjectReverseIndex, rErr))
		}
	}
	if !revLoaded {
		idx.PopulateOffsetOrder()
	}
	for i := range idxCount {
		e := idx.Entry(i)
		if e.Offset < 12 || e.Offset >= trailerOff {
			return fail(&pack.InvalidError{ID: e.ID, Location: idxPath, Subject: object.PhysicalSubjectPackIndex, Offset: e.Offset, Reason: "index entry offset out of pack data bounds"})
		}
	}
	nextOffset, err := pack.BuildNextOffsetTable(idx, trailerOff, idxPath)
	if err != nil {
		return fail(attachPackErrorLocation(err, idxPath, object.PhysicalSubjectPackIndex))
	}
	mtInfo, mtStatErr := tree.Lstat(ctx, mtimesPath)
	var mtimes []uint32
	if mtBytes, mErr := tree.ReadFile(ctx, mtimesPath); mErr == nil {
		if mtStatErr == nil {
			mtCopy := mtInfo
			mtimesEntry = &mtCopy
		}
		if mtimes, err = pack.DecodeMtimes(idx, mtBytes); err != nil {
			return fail(attachPackErrorLocation(err, mtimesPath, object.PhysicalSubjectCruftTimes))
		}
	} else if !errors.Is(mErr, filetree.ErrNoEntry) && !errors.Is(mErr, os.ErrNotExist) {
		return fail(mapTreePackErr(mtimesPath, object.PhysicalSubjectCruftTimes, mErr))
	} else if len(opts.Mtimes) == idxCount {
		mtimes = slices.Clone(opts.Mtimes)
	}
	_, keepErr := tree.Lstat(ctx, keepPath)
	_, promErr := tree.Lstat(ctx, promisorPath)
	name := filepath.Base(base)
	ipOpts := pack.DefaultIndexedPackOptions()
	ipOpts.Closer = closer
	ipOpts.PackName = name
	ipOpts.DeltaChainDepthLimit = maxDeltaChainDepth
	indexed, err := pack.OpenIndexedPack(packR, int64(packSize), idx, ipOpts)
	if err != nil {
		return fail(attachPackErrorLocation(err, packPath, object.PhysicalSubjectPackData))
	}
	packCopy, idxCopy := packStat, idxStat
	return &Packfile{
		name: name, packPath: packPath, idxPath: idxPath, revPath: revPath, mtimesPath: mtimesPath, bitmapPath: bitmapPath, keepPath: keepPath, promisorPath: promisorPath,
		format: format, tree: tree, packEntry: &packCopy, idxEntry: &idxCopy, revEntry: revEntry, mtimesEntry: mtimesEntry, packSize: packSize, idxBytes: idxBytes,
		idx: idx, indexed: indexed, nextOffset: nextOffset, mtimes: mtimes, keep: opts.Keep || (keepErr == nil), promisor: opts.Promisor || (promErr == nil),
		revLoaded: revLoaded, createdAt: cmp.Or(opts.CreatedAt, packStat.ModTime), idxMod: idxStat.ModTime,
		closeState: &packCloseState{}, promisedCache: &packPromisedCache{},
	}, nil
}

func (p *Packfile) isClosing() bool {
	return p == nil || p.closeState == nil || p.closeState.useState.Load()&packClosingBit != 0
}

func (p *Packfile) tryRetain() bool {
	if p == nil || p.closeState == nil {
		return false
	}
	for {
		cur := p.closeState.useState.Load()
		if cur&packClosingBit != 0 {
			return false
		}
		if p.closeState.useState.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (p *Packfile) release() {
	if p == nil || p.closeState == nil {
		return
	}
	if p.closeState.useState.Add(-1) == packClosingBit {
		_ = p.closeNow()
	}
}

func (p *Packfile) retireHandle() error {
	if p == nil || p.closeState == nil {
		return nil
	}
	for {
		cur := p.closeState.useState.Load()
		if cur&packClosingBit != 0 {
			if cur == packClosingBit {
				return p.closeNow()
			}
			return nil
		}
		if p.closeState.useState.CompareAndSwap(cur, cur|packClosingBit) {
			if cur == 0 {
				return p.closeNow()
			}
			return nil
		}
	}
}

func (p *Packfile) closeNow() error {
	if p == nil || p.closeState == nil {
		return nil
	}
	p.closeState.once.Do(func() {
		if p.indexed != nil {
			p.closeState.err = p.indexed.Close()
		} else if p.file != nil {
			p.closeState.err = p.file.Close()
		}
	})
	return p.closeState.err
}

// Close marks p closing and closes its underlying file descriptor when unpinned.
func (p *Packfile) Close() error {
	if p == nil || p.closeState == nil {
		return nil
	}
	p.closeState.useState.Or(packClosingBit)
	return p.closeNow()
}

// IndexedPack returns the decoded [*pack.IndexedPack] reader for p.
func (p *Packfile) IndexedPack() *pack.IndexedPack { return p.indexed }

// Mtimes returns a copy of p's `.mtimes` table in index order, or nil for non-cruft packs.
func (p *Packfile) Mtimes() []uint32 { return slices.Clone(p.mtimes) }

// NextOffset returns a copy of the per-entry end-offset table in index order.
func (p *Packfile) NextOffset() []uint64 { return slices.Clone(p.nextOffset) }

// NextOffsetAt returns the pack byte offset immediately following index entry
// idxPos, or (0, false) when p is nil or idxPos is out of bounds.
func (p *Packfile) NextOffsetAt(idxPos uint32) (uint64, bool) {
	if p == nil || uint64(idxPos) >= uint64(len(p.nextOffset)) {
		return 0, false
	}
	return p.nextOffset[idxPos], true
}

// Name returns the pack stem (`pack-<hex>`) without file extension.
func (p *Packfile) Name() string { return p.name }

// Count returns the number of object entries in p's index.
func (p *Packfile) Count() uint32 { return uint32(p.idx.Count()) }

// PackChecksum returns the packfile trailer digest recorded in p's index.
func (p *Packfile) PackChecksum() object.ID { return p.idx.PackChecksum }

// PackPath returns the path to p's `.pack` file.
func (p *Packfile) PackPath() string { return p.packPath }

// IndexPath returns the path to p's `.idx` file.
func (p *Packfile) IndexPath() string { return p.idxPath }

// ReversePath returns the path to p's `.rev` sidecar file.
func (p *Packfile) ReversePath() string { return p.revPath }

// MtimesPath returns the path to p's `.mtimes` sidecar file.
func (p *Packfile) MtimesPath() string { return p.mtimesPath }

// BitmapPath returns the path to p's `.bitmap` sidecar file, or "" if p is nil.
func (p *Packfile) BitmapPath() string {
	if p == nil {
		return ""
	}
	return p.bitmapPath
}

// KeepPath returns the path to p's `.keep` sidecar file.
func (p *Packfile) KeepPath() string { return p.keepPath }

// PromisorPath returns the path to p's `.promisor` sidecar file.
func (p *Packfile) PromisorPath() string { return p.promisorPath }

// Index returns the decoded [*pack.Index] for p.
func (p *Packfile) Index() *pack.Index { return p.idx }

// PackSize returns the byte length of p's `.pack` file.
func (p *Packfile) PackSize() uint64 { return p.packSize }

// Keep reports whether p has an accompanying `.keep` marker.
func (p *Packfile) Keep() bool { return p.keep }

// Promisor reports whether p has an accompanying `.promisor` marker.
func (p *Packfile) Promisor() bool { return p.promisor }

// Cruft reports whether p carries a loaded `.mtimes` table.
func (p *Packfile) Cruft() bool { return len(p.mtimes) > 0 }

// ReverseIndexLoaded reports whether p's `.rev` reverse index was loaded from disk.
func (p *Packfile) ReverseIndexLoaded() bool { return p.revLoaded }

// IndexModTime returns the observed modification time of p's `.idx` file.
func (p *Packfile) IndexModTime() time.Time { return p.idxMod }

// CreatedAt returns the pack modification timestamp used for pack recency ordering.
func (p *Packfile) CreatedAt() time.Time { return p.createdAt }

// Lookup searches p's index for id and returns its index position and entry when found.
func (p *Packfile) Lookup(id object.ID) (uint32, pack.IndexEntry, bool) {
	e, pos, ok := p.idx.Lookup(id)
	return uint32(pos), e, ok
}

// LookupByOffset searches p's reverse index for pack byte offset off and returns
// its index position and entry when found.
func (p *Packfile) LookupByOffset(off uint64) (uint32, pack.IndexEntry, bool) {
	e, pos, ok := p.idx.LookupByOffset(off)
	return uint32(pos), e, ok
}

// EntryAge returns the per-entry `.mtimes` timestamp at idxPos when present, or
// [Packfile.CreatedAt] otherwise.
func (p *Packfile) EntryAge(idxPos int) time.Time {
	if idxPos >= 0 && idxPos < len(p.mtimes) {
		return time.Unix(int64(p.mtimes[idxPos]), 0).UTC()
	}
	return p.createdAt
}

func newStore(packDir string, format object.Format, opts Options) (*Store, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if opts.MinPrefixHexLen < 0 || opts.MinPrefixHexLen > format.HexSize() {
		return nil, &object.InvalidPrefixError{Format: format, Prefix: fmt.Sprintf("min=%d", opts.MinPrefixHexLen)}
	}
	idxVer := cmp.Or(opts.IndexVersion, 2)
	if idxVer != 1 && idxVer != 2 {
		return nil, &pack.InvalidOptionsError{Field: "IndexVersion", Value: strconv.Itoa(idxVer), Reason: "index version must be 1 or 2"}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		opts.Clock = nil
	}
	lockFile, unlockFile := opts.LockFileExclusive, opts.UnlockFile
	if lockFile == nil {
		lockFile = fsio.LockFileExclusive
	}
	if unlockFile == nil {
		unlockFile = fsio.UnlockFile
	}
	pins := opts.Pins
	if pins == nil {
		pins = NewPackPinRegistry()
	}
	s := &Store{
		format: format, packDir: packDir, clock: cmp.Or(opts.Clock, object.SystemClock()), writeReverseIndex: opts.WriteReverseIndex, readReverseIndex: opts.ReadReverseIndex,
		ignoreCorruptRev: opts.IgnoreCorruptRev, requirePack: opts.RequirePackForIdx, lexicalOrder: opts.LexicalOrder, indexVersion: idxVer, minPrefixHexLen: max(0, opts.MinPrefixHexLen),
		sharedPerm: opts.SharedPerm, pins: pins, retired: make(map[string]*Packfile),
		baseRead: opts.BaseReader, packLocks: make(map[string]*sync.Mutex), lockFile: lockFile, unlockFile: unlockFile,
		onChange: opts.OnChange, onPackRemoved: opts.OnPackRemoved,
	}
	s.midxEpoch.Store(1)
	return s, nil
}

// Open opens a directory-backed pack [Store] over packDir for format with opts,
// scanning any existing packfiles in packDir.
func Open(ctx context.Context, packDir string, format object.Format, opts Options) (*Store, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	s, err := newStore(packDir, format, opts)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(packDir) == "" {
		return nil, &object.StorageFailureError{Cause: errors.New("empty packDir")}
	}
	if err := s.scanDirWithOptions(ctx, packDir, s.defaultPackfileOptions()); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// OpenTree opens a pack [Store] over a confined [filetree.Tree] without taking
// Close ownership of tree, scanning any existing packfiles in tree.
func OpenTree(ctx context.Context, tree filetree.Tree, format object.Format, opts Options) (*Store, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	s, err := newStore("", format, opts)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &object.StorageFailureError{Cause: errors.New("nil filetree.Tree in OpenTree")}
	}
	s.tree = tree
	if err := s.scanTreeWithOptions(ctx, tree, s.defaultPackfileOptions()); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// NewEmpty creates a directory-free pack [Store] for dynamic [Store.AddPackfile]
// and [Store.ScanDir] composition without an initial packDir.
func NewEmpty(format object.Format, opts Options) (*Store, error) {
	return newStore("", format, opts)
}

func (s *Store) defaultPackfileOptions() PackfileOptions {
	return PackfileOptions{ReadReverseIndex: s.readReverseIndex, IgnoreCorruptRev: s.ignoreCorruptRev, RequirePackForIdx: s.requirePack}
}
func (s *Store) refreshMIDXHandlesLocked() {
	if len(s.packs) == 0 {
		s.midxHandles.Store(nil)
		s.midxEpoch.Add(1)
		return
	}
	out := make([]midx.PackHandle, len(s.packs))
	for i, pf := range s.packs {
		out[i] = &midxPackHandle{s: s, pf: pf}
	}
	s.midxHandles.Store(&out)
	s.midxEpoch.Add(1)
}

func (s *Store) isClosed() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	return closed
}

func (s *Store) checkClosed() error {
	if s.isClosed() {
		return &object.StorageFailureError{Location: s.packDir, Cause: errPackStoreClosed}
	}
	return nil
}

// Close retires all active and deferred packfile handles held by s.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.scanMu.Lock()
	s.mu.Lock()
	s.closed = true
	packs, retired := slices.Clone(s.packs), make([]*Packfile, 0, len(s.retired))
	for _, pf := range s.retired {
		retired = append(retired, pf)
	}
	s.packs, s.retired = nil, make(map[string]*Packfile)
	s.refreshMIDXHandlesLocked()
	s.mu.Unlock()
	s.scanMu.Unlock()
	var firstErr error
	for _, list := range [][]*Packfile{packs, retired} {
		for _, pf := range list {
			if err := pf.retireHandle(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// Format returns the object hash format of s.
func (s *Store) Format() object.Format { return s.format }

// PackDir returns the pack directory path when s was opened via [Open], or ""
// when opened via [OpenTree].
func (s *Store) PackDir() string { return s.packDir }

// Pins returns the [*PackPinRegistry] coordinating pack pin lifetimes for s.
func (s *Store) Pins() *PackPinRegistry { return s.pins }

// PackLocksTaken returns the count of unlisted-pack coordination locks acquired by s.
func (s *Store) PackLocksTaken() int { s.mu.RLock(); defer s.mu.RUnlock(); return s.packLocksTaken }

// SetBaseReader updates the external [object.Reader] used to resolve thin-pack
// REF_DELTA bases.
func (s *Store) SetBaseReader(r object.Reader) {
	s.mu.Lock()
	s.baseRead = r
	s.mu.Unlock()
}

// Packfiles returns a snapshot slice of active [*Packfile] handles in lookup order.
func (s *Store) Packfiles() []*Packfile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.packs)
}

// DeferredPackfiles returns a snapshot map of pack stems to retired [*Packfile]
// handles awaiting final pin release.
func (s *Store) DeferredPackfiles() map[string]*Packfile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*Packfile, len(s.retired))
	for k, v := range s.retired {
		out[k] = v
	}
	return out
}

// DeferPackfile marks pf deferred in s's pin registry and retains pf in the
// retired handle map.
func (s *Store) DeferPackfile(pf *Packfile) {
	if pf != nil {
		s.pins.MarkDeferred(pf.name)
		s.mu.Lock()
		s.retired[pf.name] = pf
		s.mu.Unlock()
	}
}

// IsPackActiveOrDeferred reports whether packID is currently active or awaiting
// deferred retirement in s.
func (s *Store) IsPackActiveOrDeferred(packID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retired[packID] != nil || slices.ContainsFunc(s.packs, func(p *Packfile) bool { return p.name == packID })
}
func (s *Store) isPackInstanceKept(pf *Packfile) bool {
	if s == nil || pf == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if r := s.retired[pf.name]; r != nil && r.closeState == pf.closeState {
		return true
	}
	for _, p := range s.packs {
		if p.closeState == pf.closeState {
			return true
		}
	}
	return false
}

func (s *Store) isPackInstanceActive(pf *Packfile, wantSum object.ID) bool {
	if s == nil || pf == nil || pf.closeState == nil || !wantSum.IsSet() {
		return false
	}
	if pf.isClosing() || pf.PackChecksum() != wantSum {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return false
	}
	for _, p := range s.packs {
		if p != nil && p.closeState == pf.closeState && !p.isClosing() && p.PackChecksum() == wantSum {
			return true
		}
	}
	return false
}

// WithPackModTime updates the cached modification time of packName in s and
// returns the updated [*Packfile] handle, or nil when packName is not active.
func (s *Store) WithPackModTime(packName string, newMod time.Time) *Packfile {
	s.mu.RLock()
	var targetPath string
	var hasTree bool
	for _, p := range s.packs {
		if p.name == packName {
			targetPath = p.packPath
			hasTree = s.tree != nil
			break
		}
	}
	s.mu.RUnlock()
	var (
		updatedMeta  osFileMeta
		updatedEntry *filetree.EntryInfo
	)
	if targetPath != "" {
		if hasTree {
			if info, err := s.tree.Lstat(context.Background(), targetPath); err == nil {
				infoCopy := info
				updatedEntry = &infoCopy
			}
		} else if meta, _, err := statOSFileMeta(targetPath); err == nil {
			updatedMeta = meta
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, p := range s.packs {
		if p.name == packName {
			cloned := *p
			cloned.createdAt = newMod
			if updatedMeta.present {
				cloned.packMeta = updatedMeta
			}
			if updatedEntry != nil {
				cloned.packEntry = updatedEntry
			}
			s.packs[i] = &cloned
			s.refreshMIDXHandlesLocked()
			return &cloned
		}
	}
	return nil
}

// AddPackfile registers pf in s's active pack list, replacing any existing
// handle with the same stem.
func (s *Store) AddPackfile(pf *Packfile) error {
	if pf == nil {
		return &pack.InvalidError{Reason: "nil Packfile"}
	}
	if pf.format != s.format {
		return &object.FormatMismatchError{Expected: s.format, Actual: pf.format}
	}
	s.wirePackfileBaseReader(pf)
	var replaced *Packfile
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = pf.retireHandle()
		return &object.StorageFailureError{Location: s.packDir, Cause: errPackStoreClosed}
	}
	if i := slices.IndexFunc(s.packs, func(e *Packfile) bool { return e.name == pf.name }); i >= 0 {
		if s.packs[i] != pf {
			replaced = s.packs[i]
		}
		s.packs[i] = pf
	} else if !slices.Contains(s.packs, pf) {
		s.packs = append([]*Packfile{pf}, s.packs...)
	}
	s.refreshMIDXHandlesLocked()
	if replaced != nil && (replaced.closeState == pf.closeState || (s.retired[replaced.name] != nil && s.retired[replaced.name].closeState == replaced.closeState)) {
		replaced = nil
	}
	s.mu.Unlock()
	if replaced != nil {
		_ = replaced.retireHandle()
	}
	s.notifyChange()
	return nil
}

func (s *Store) notifyChange() {
	if s.onChange != nil {
		s.onChange()
	}
}

func (s *Store) notifyPackRemoved() {
	if s.onPackRemoved != nil {
		s.onPackRemoved()
	}
}

// Rescan rescans s's backing pack directory or [filetree.Tree] and updates the
// active packfile inventory.
func (s *Store) Rescan(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if s.tree != nil {
		return s.scanTreeWithOptions(ctx, s.tree, s.defaultPackfileOptions())
	}
	dir := s.PackDir()
	if dir == "" {
		return nil
	}
	return s.ScanDirWithOptions(dir, s.defaultPackfileOptions())
}

// ScanDir scans dir using s's default [PackfileOptions] and updates s's active
// packfile inventory.
func (s *Store) ScanDir(dir string) error {
	return s.ScanDirWithOptions(dir, s.defaultPackfileOptions())
}
func isListedIdxFilename(format object.Format, name string, strict bool) (string, bool) {
	return pack.ParseListedIdxFilename(format, name, strict)
}
func (s *Store) retireRemovedPack(old *Packfile) {
	s.mu.Lock()
	prev := s.retired[old.name]
	s.retired[old.name] = old
	s.mu.Unlock()
	if prev != nil && prev.closeState != old.closeState {
		_ = prev.retireHandle()
	}
	s.pins.RetireOrDefer(old.name, func() {
		s.mu.Lock()
		if r := s.retired[old.name]; r != nil && r.closeState == old.closeState {
			delete(s.retired, old.name)
		}
		s.mu.Unlock()
		_ = old.retireHandle()
	})
}

func clonePackMetadataIfChanged(existing *Packfile, keep, promisor bool, createdAt, idxMod time.Time) *Packfile {
	if existing.keep == keep && existing.promisor == promisor && existing.createdAt.Equal(createdAt) && existing.idxMod.Equal(idxMod) {
		return existing
	}
	cloned := *existing
	cloned.keep, cloned.promisor = keep, promisor
	cloned.createdAt, cloned.idxMod = createdAt, idxMod
	return &cloned
}

func (s *Store) sortScannedPacks(opened []*Packfile) {
	slices.SortFunc(opened, func(a, b *Packfile) int {
		if !s.lexicalOrder && !a.idxMod.Equal(b.idxMod) {
			if a.idxMod.After(b.idxMod) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
}

func (s *Store) delistPackLocked(packName string, target *Packfile, removeAnyRetired bool) []*Packfile {
	var removed []*Packfile
	if r := s.retired[packName]; r != nil && (removeAnyRetired || target == nil || r.closeState == target.closeState) {
		removed = append(removed, r)
		delete(s.retired, packName)
	}
	s.packs = slices.DeleteFunc(s.packs, func(p *Packfile) bool {
		if p.name == packName {
			removed = append(removed, p)
			return true
		}
		return false
	})
	s.refreshMIDXHandlesLocked()
	return removed
}

func (s *Store) replaceScannedPacks(opened []*Packfile, reusedStates map[*packCloseState]bool, openedNames map[string]bool) bool {
	liveOpened := opened[:0]
	for _, pf := range opened {
		if pf != nil && !pf.isClosing() {
			liveOpened = append(liveOpened, pf)
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		for _, pf := range liveOpened {
			if !reusedStates[pf.closeState] {
				_ = pf.retireHandle()
			}
		}
		return false
	}
	oldPacks := s.packs
	s.packs = liveOpened
	s.refreshMIDXHandlesLocked()
	retiredStates := make(map[*packCloseState]bool, len(s.retired))
	for _, rpf := range s.retired {
		if rpf != nil && rpf.closeState != nil {
			retiredStates[rpf.closeState] = true
		}
	}
	s.mu.Unlock()
	removedAny := false
	for _, old := range oldPacks {
		if reusedStates[old.closeState] {
			continue
		}
		if openedNames[old.name] {
			if !retiredStates[old.closeState] {
				_ = old.retireHandle()
			}
			continue
		}
		removedAny = true
		s.retireRemovedPack(old)
	}
	return removedAny
}

func (s *Store) scanTreeWithOptions(ctx context.Context, tree filetree.Reader, opts PackfileOptions) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	s.scanMu.Lock()
	if err := s.checkClosed(); err != nil {
		s.scanMu.Unlock()
		return err
	}
	var notifyRemoved bool
	defer func() {
		s.scanMu.Unlock()
		if notifyRemoved {
			s.notifyPackRemoved()
		}
	}()
	entries, err := tree.ReadDir(ctx, "")
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			s.mu.Lock()
			oldPacks := s.packs
			s.packs = nil
			s.refreshMIDXHandlesLocked()
			s.mu.Unlock()
			for _, old := range oldPacks {
				s.retireRemovedPack(old)
			}
			notifyRemoved = len(oldPacks) > 0
			return nil
		}
		return translatePackTreeErr("", err)
	}
	s.mu.RLock()
	existingByName := make(map[string]*Packfile, len(s.packs))
	for _, pf := range s.packs {
		existingByName[pf.name] = pf
	}
	s.mu.RUnlock()
	readRev, requirePack := opts.ReadReverseIndex, opts.RequirePackForIdx || s.requirePack
	var opened []*Packfile
	reusedStates, openedNames := make(map[*packCloseState]bool), make(map[string]bool)
	var firstScanErr error
	recordScanErr := func(err error) {
		if err != nil && firstScanErr == nil {
			firstScanErr = err
		}
	}
	closeNewOpened := func() {
		for _, pf := range opened {
			if !reusedStates[pf.closeState] {
				_ = pf.Close()
			}
		}
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			closeNewOpened()
			return err
		}
		if e.Kind == filetree.KindDirectory {
			continue
		}
		stem, ok := isListedIdxFilename(s.format, e.Name, requirePack)
		if !ok || s.pins.isRetirePending(stem) {
			continue
		}
		idxPath, packPath := e.Name, stem+".pack"
		idxStat, iErr := tree.Lstat(ctx, idxPath)
		if iErr != nil {
			if c := filetree.Classify(iErr); c.Kind == filetree.KindCanceled {
				closeNewOpened()
				return c.Cause
			}
			if !errors.Is(iErr, filetree.ErrNoEntry) && !errors.Is(iErr, os.ErrNotExist) && requirePack {
				recordScanErr(mapTreePackErr(idxPath, object.PhysicalSubjectPackIndex, iErr))
			}
			continue
		}
		packStat, pErr := tree.Lstat(ctx, packPath)
		if pErr != nil {
			if c := filetree.Classify(pErr); c.Kind == filetree.KindCanceled {
				closeNewOpened()
				return c.Cause
			}
			if requirePack {
				recordScanErr(mapTreePackErr(packPath, object.PhysicalSubjectPackData, pErr))
			}
			continue
		}
		if existing, ok := existingByName[stem]; ok && !existing.isClosing() && len(opts.Mtimes) == 0 && sameOptionalEntryInfo(existing.packEntry, &packStat) && sameOptionalEntryInfo(existing.idxEntry, &idxStat) {
			var revEntry, mtimesEntry *filetree.EntryInfo
			if readRev {
				if revInfo, rErr := tree.Lstat(ctx, existing.revPath); rErr == nil {
					revCopy := revInfo
					revEntry = &revCopy
				}
			}
			if mtInfo, mErr := tree.Lstat(ctx, existing.mtimesPath); mErr == nil {
				mtCopy := mtInfo
				mtimesEntry = &mtCopy
			}
			if sameOptionalEntryInfo(existing.revEntry, revEntry) && sameOptionalEntryInfo(existing.mtimesEntry, mtimesEntry) {
				_, kErr := tree.Lstat(ctx, existing.keepPath)
				_, prErr := tree.Lstat(ctx, existing.promisorPath)
				reusedPf := clonePackMetadataIfChanged(
					existing,
					opts.Keep || (kErr == nil),
					opts.Promisor || (prErr == nil),
					cmp.Or(opts.CreatedAt, packStat.ModTime),
					idxStat.ModTime,
				)
				opened = append(opened, reusedPf)
				reusedStates[reusedPf.closeState] = true
				openedNames[reusedPf.name] = true
				continue
			}
		}
		pf, oErr := OpenTreePackfile(ctx, tree, packPath, idxPath, s.format, opts)
		if oErr != nil {
			if errors.Is(oErr, context.Canceled) || errors.Is(oErr, context.DeadlineExceeded) {
				closeNewOpened()
				return oErr
			}
			recordScanErr(oErr)
			continue
		}
		s.wirePackfileBaseReader(pf)
		opened, openedNames[pf.name] = append(opened, pf), true
	}
	s.sortScannedPacks(opened)
	notifyRemoved = s.replaceScannedPacks(opened, reusedStates, openedNames)
	return firstScanErr
}

// ScanDirWithOptions scans dir with explicit [PackfileOptions] and updates s's
// active packfile inventory.
func (s *Store) ScanDirWithOptions(dir string, opts PackfileOptions) error {
	return s.scanDirWithOptions(context.Background(), dir, opts)
}

func (s *Store) scanDirWithOptions(ctx context.Context, dir string, opts PackfileOptions) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	s.scanMu.Lock()
	if err := s.checkClosed(); err != nil {
		s.scanMu.Unlock()
		return err
	}
	var notifyRemoved bool
	defer func() {
		s.scanMu.Unlock()
		if notifyRemoved {
			s.notifyPackRemoved()
		}
	}()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.mu.Lock()
			oldPacks := s.packs
			s.packs = nil
			s.refreshMIDXHandlesLocked()
			s.mu.Unlock()
			for _, old := range oldPacks {
				s.retireRemovedPack(old)
			}
			notifyRemoved = len(oldPacks) > 0
			return nil
		}
		return &object.StorageFailureError{Location: dir, Cause: err}
	}
	s.mu.RLock()
	existingByName := make(map[string]*Packfile, len(s.packs))
	for _, pf := range s.packs {
		existingByName[pf.name] = pf
	}
	s.mu.RUnlock()
	readRev, requirePack := opts.ReadReverseIndex, opts.RequirePackForIdx || s.requirePack
	var opened []*Packfile
	reusedStates, openedNames := make(map[*packCloseState]bool), make(map[string]bool)
	var firstScanErr error
	recordScanErr := func(err error) {
		if err != nil && firstScanErr == nil {
			firstScanErr = err
		}
	}
	closeNewOpened := func() {
		for _, pf := range opened {
			if !reusedStates[pf.closeState] {
				_ = pf.Close()
			}
		}
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			closeNewOpened()
			return err
		}
		if e.IsDir() {
			continue
		}
		stem, ok := isListedIdxFilename(s.format, e.Name(), requirePack)
		if !ok || s.pins.isRetirePending(stem) {
			continue
		}
		idxPath, packPath := filepath.Join(dir, e.Name()), filepath.Join(dir, stem+".pack")
		idxMeta, idxFi, iErr := statOSFileMeta(idxPath)
		if iErr != nil {
			if !errors.Is(iErr, os.ErrNotExist) && requirePack {
				recordScanErr(&object.StorageFailureError{Location: idxPath, Cause: iErr})
			}
			continue
		}
		packMeta, packFi, pErr := statOSFileMeta(packPath)
		if pErr != nil {
			if requirePack {
				recordScanErr(&object.StorageFailureError{Location: packPath, Cause: pErr})
			}
			continue
		}
		if existing, ok := existingByName[stem]; ok && !existing.isClosing() && len(opts.Mtimes) == 0 && sameOSFileMeta(existing.packMeta, packMeta) && sameOSFileMeta(existing.idxMeta, idxMeta) {
			var revMeta, mtimesMeta osFileMeta
			if readRev {
				revMeta, _, _ = statOSFileMeta(existing.revPath)
			}
			mtimesMeta, _, _ = statOSFileMeta(existing.mtimesPath)
			if sameOSFileMeta(existing.revMeta, revMeta) && sameOSFileMeta(existing.mtimesMeta, mtimesMeta) {
				_, kErr := os.Stat(existing.keepPath)
				_, prErr := os.Stat(existing.promisorPath)
				reusedPf := clonePackMetadataIfChanged(
					existing,
					opts.Keep || (kErr == nil),
					opts.Promisor || (prErr == nil),
					cmp.Or(opts.CreatedAt, packFi.ModTime()),
					idxFi.ModTime(),
				)
				opened = append(opened, reusedPf)
				reusedStates[reusedPf.closeState] = true
				openedNames[reusedPf.name] = true
				continue
			}
		}
		pf, oErr := OpenPackfile(ctx, packPath, idxPath, s.format, opts)
		if oErr != nil {
			if errors.Is(oErr, context.Canceled) || errors.Is(oErr, context.DeadlineExceeded) {
				closeNewOpened()
				return oErr
			}
			recordScanErr(oErr)
			continue
		}
		s.wirePackfileBaseReader(pf)
		opened, openedNames[pf.name] = append(opened, pf), true
	}
	s.sortScannedPacks(opened)
	notifyRemoved = s.replaceScannedPacks(opened, reusedStates, openedNames)
	return firstScanErr
}

func (s *Store) unlinkPackFilesDurable(target *Packfile) error {
	if target == nil {
		return nil
	}
	removePath := func(p string) error {
		if s.tree != nil {
			err := s.tree.Remove(context.Background(), p)
			if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, filetree.ErrNoEntry) {
				return nil
			}
			return translatePackTreeErr(p, err)
		}
		_, err := removePackHostFile(p)
		if err != nil {
			return &object.StorageFailureError{Location: p, Cause: err}
		}
		return nil
	}
	var pDir string
	if target.idxPath != "" {
		if err := removePath(target.idxPath); err != nil {
			return err
		}
		if s.tree == nil {
			pDir = filepath.Dir(target.idxPath)
			if err := fsio.SyncDir(pDir); err != nil {
				return &object.OutcomeUnknownError{Subject: target.idxPath, RenameCompleted: true, Cause: err}
			}
		}
	}
	var firstErr error
	for _, p := range []string{target.revPath, target.mtimesPath, target.bitmapPath, target.keepPath, target.promisorPath, target.packPath} {
		if p == "" {
			continue
		}
		if rErr := removePath(p); rErr != nil && firstErr == nil {
			firstErr = rErr
		}
	}
	if s.tree == nil && pDir != "" {
		_ = fsio.SyncDir(pDir)
	}
	return firstErr
}

// RetirePackfile delists packName from active lookups and retires (and optionally
// unlinks) its files immediately when unpinned, or defers completion until the
// last pin releases.
func (s *Store) RetirePackfile(packName string, deleteFiles bool) (retiredNow bool, err error) {
	s.mu.Lock()
	var target, replacedRetired *Packfile
	if i := slices.IndexFunc(s.packs, func(pf *Packfile) bool { return pf.name == packName }); i >= 0 {
		target = s.packs[i]
		s.packs = slices.Delete(s.packs, i, i+1)
		s.refreshMIDXHandlesLocked()
		if prev := s.retired[packName]; prev != nil && prev.closeState != target.closeState {
			replacedRetired = prev
		}
		s.retired[packName] = target
	} else {
		target = s.retired[packName]
	}
	s.mu.Unlock()
	if replacedRetired != nil {
		_ = replacedRetired.retireHandle()
	}
	if target == nil {
		return true, nil
	}
	var removeErr error
	retiredImmediate := s.pins.RetireOrDefer(packName, func() {
		s.scanMu.Lock()
		s.mu.Lock()
		removed := s.delistPackLocked(packName, target, deleteFiles)
		s.mu.Unlock()
		_ = target.retireHandle()
		for _, pf := range removed {
			if pf != nil && pf.closeState != target.closeState {
				_ = pf.retireHandle()
			}
		}
		if deleteFiles {
			removeErr = s.unlinkPackFilesDurable(target)
		}
		s.scanMu.Unlock()
		s.notifyPackRemoved()
		if deleteFiles {
			s.notifyChange()
		}
	})
	if !retiredImmediate {
		return false, nil
	}
	return true, removeErr
}

// DelistAndRemovePackfile invalidates pins on pf, delists pf from s, retires its
// open handle, and durably unlinks its `.idx`, `.pack`, and sidecar files.
func (s *Store) DelistAndRemovePackfile(pf *Packfile) error {
	if pf == nil {
		return nil
	}
	s.pins.InvalidatePack(pf.name)
	s.scanMu.Lock()
	s.mu.Lock()
	removed := s.delistPackLocked(pf.name, pf, true)
	s.mu.Unlock()
	_ = pf.retireHandle()
	for _, r := range removed {
		if r != nil && r.closeState != pf.closeState {
			_ = r.retireHandle()
		}
	}
	err := s.unlinkPackFilesDurable(pf)
	s.scanMu.Unlock()
	s.notifyPackRemoved()
	s.notifyChange()
	return err
}

// HostPack converts p into a store-agnostic [repack.HostPack] descriptor.
func (p *Packfile) HostPack() repack.HostPack {
	if p == nil {
		return repack.HostPack{}
	}
	return repack.HostPack{
		Name:               p.Name(),
		ID:                 p.PackPath(),
		IdxID:              p.IndexPath(),
		PackSize:           p.PackSize(),
		ModTime:            p.CreatedAt(),
		IdxModTime:         p.IndexModTime(),
		Keep:               p.Keep(),
		Promisor:           p.Promisor(),
		Cruft:              p.Cruft(),
		ReverseIndexLoaded: p.ReverseIndexLoaded(),
		Index:              p.Index(),
		Mtimes:             p.Mtimes(),
		PromisorRefs:       p.PromisorRefs(),
	}
}

// RescanPacks rescans the store's pack directory, satisfying [repack.PackBrick].
func (s *Store) RescanPacks(ctx context.Context) error {
	return s.Rescan(ctx)
}

// Packs returns the store's active packfiles as [repack.HostPack] descriptors,
// satisfying [repack.PackBrick].
func (s *Store) Packs() []repack.HostPack {
	pfs := s.Packfiles()
	out := make([]repack.HostPack, len(pfs))
	for i, pf := range pfs {
		out[i] = pf.HostPack()
	}
	return out
}

// RetirePack synchronously delists and durably unlinks stem from the store
// when no reader pins are active on stem, satisfying [repack.PackBrick]. When
// an active reader pin protects stem, RetirePack marks stem deferred without
// unlinking its files and returns [*repack.PackPinnedError]
// ([repack.ErrPackPinned]) so a later maintenance round can retry under lock.
func (s *Store) RetirePack(ctx context.Context, stem string) (string, error) {
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	s.mu.RLock()
	var target *Packfile
	if i := slices.IndexFunc(s.packs, func(pf *Packfile) bool { return pf.name == stem }); i >= 0 {
		target = s.packs[i]
	} else {
		target = s.retired[stem]
	}
	s.mu.RUnlock()
	if target == nil {
		return "", nil
	}
	retiredPath := target.packPath
	var removeErr error
	retired := s.pins.TryRetireIfUnpinned(stem, func() {
		s.scanMu.Lock()
		s.mu.Lock()
		removed := s.delistPackLocked(stem, target, true)
		s.mu.Unlock()
		_ = target.retireHandle()
		for _, pf := range removed {
			if pf != nil && pf.closeState != target.closeState {
				_ = pf.retireHandle()
			}
		}
		removeErr = s.unlinkPackFilesDurable(target)
		s.scanMu.Unlock()
		s.notifyPackRemoved()
		s.notifyChange()
	})
	if !retired {
		s.mu.Lock()
		if s.retired[stem] == nil {
			s.retired[stem] = target
		}
		s.mu.Unlock()
		return "", &repack.PackPinnedError{Pack: stem}
	}
	return retiredPath, removeErr
}

// MIDXPacks returns active pack handles for [midx.PackSource].
func (s *Store) MIDXPacks() []midx.PackHandle {
	p := s.midxHandles.Load()
	if p == nil {
		return nil
	}
	return slices.Clone(*p)
}

// MIDXPackEpoch returns a monotonically non-decreasing non-zero generation token
// that advances whenever s's active pack list changes, satisfying [midx.PackEpochSource].
func (s *Store) MIDXPackEpoch() uint64 {
	if s == nil {
		return 0
	}
	return s.midxEpoch.Load()
}

// MIDXPackCandidates returns active pack index candidates for [midx.CandidatePackSource].
func (s *Store) MIDXPackCandidates() []midx.PackCandidate {
	pfs := s.Packfiles()
	out := make([]midx.PackCandidate, len(pfs))
	for i, pf := range pfs {
		out[i] = midx.PackCandidate{
			IdxName: pf.Name() + ".idx",
			Mtime:   pf.CreatedAt(),
			Entries: pf.Index().Entries,
		}
	}
	return out
}

func (h *midxPackHandle) Name() string { return h.pf.Name() }
func (h *midxPackHandle) PackChecksum() object.ID {
	if h == nil || h.pf == nil || h.pf.isClosing() {
		return object.ID{}
	}
	return h.pf.PackChecksum()
}
func (h *midxPackHandle) LookupByOffset(offset uint64) (uint32, pack.IndexEntry, bool) {
	return h.pf.LookupByOffset(offset)
}
func (h *midxPackHandle) HeaderAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, error) {
	if err := checkContext(ctx); err != nil {
		return object.KindInvalid, 0, object.AttachSourceErrorID(id, err)
	}
	if h == nil || h.pf == nil || !h.pf.tryRetain() {
		return object.KindInvalid, 0, &object.StaleError{ID: id}
	}
	defer h.pf.release()
	return h.pf.IndexedPack().HeaderAtOffsetForID(ctx, id, offset)
}
func (h *midxPackHandle) OpenAtOffsetForID(ctx context.Context, offset uint64, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	if err := checkContext(ctx); err != nil {
		return object.KindInvalid, 0, nil, object.AttachSourceErrorID(id, err)
	}
	if h == nil || h.pf == nil || !h.pf.tryRetain() {
		return object.KindInvalid, 0, nil, &object.StaleError{ID: id}
	}
	var (
		pin       pack.EntryPin
		committed bool
	)
	defer func() {
		if !committed {
			h.pf.release()
			if pin != nil {
				_ = pin.Release()
			}
		}
	}()
	if h.s != nil {
		var ok bool
		pin, ok = h.s.pins.acquireStorePin(h.pf.name, id, nil, h.s, h.pf, true)
		if !ok {
			return object.KindInvalid, 0, nil, &object.StaleError{ID: id}
		}
	}
	kind, sz, rc, err := h.pf.IndexedPack().OpenAnyAtOffsetForID(ctx, id, offset)
	if err != nil {
		return object.KindInvalid, 0, nil, err
	}
	committed = true
	return kind, sz, &pinnedStreamReader{rc: rc, pf: h.pf, pin: pin}, nil
}
func (h *midxPackHandle) ReadStoredEntryAtOffset(ctx context.Context, offset uint64, id object.ID) (pack.StoredEntry, bool, error) {
	if h == nil || h.s == nil || h.pf == nil {
		return pack.StoredEntry{}, false, &object.StaleError{ID: id}
	}
	_, entry, ok := h.pf.LookupByOffset(offset)
	if !ok || entry.ID != id {
		return pack.StoredEntry{}, false, &object.MissingObjectError{ID: id}
	}
	return h.s.ReadStoredEntryFromPack(ctx, h.pf, entry)
}
func (h *midxPackHandle) StoredSizeAtOffset(ctx context.Context, offset uint64, id object.ID) (uint64, error) {
	if h == nil || h.pf == nil {
		return 0, &object.MissingObjectError{ID: id}
	}
	return h.pf.StoredSizeAtOffset(ctx, offset, id)
}

// MeasurePacks counts and returns the sorted names of local non-.keep packs
// (including cruft and promisor packs) without mutating store or file state.
func (s *Store) MeasurePacks(ctx context.Context) (PackMeasurement, error) {
	if err := checkContext(ctx); err != nil {
		return PackMeasurement{}, err
	}
	if err := s.checkClosed(); err != nil {
		return PackMeasurement{}, err
	}
	if s.tree != nil {
		entries, err := s.tree.ReadDir(ctx, "")
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
				return PackMeasurement{}, nil
			}
			return PackMeasurement{}, translatePackTreeErr("", err)
		}
		var names []string
		for _, e := range entries {
			if err := checkContext(ctx); err != nil {
				return PackMeasurement{}, err
			}
			if e.Kind == filetree.KindDirectory {
				continue
			}
			stem, ok := pack.ParseListedIdxFilename(s.format, e.Name, true)
			if !ok {
				continue
			}
			if _, pErr := s.tree.Lstat(ctx, stem+".pack"); pErr != nil {
				continue
			}
			if _, kErr := s.tree.Lstat(ctx, stem+".keep"); kErr == nil {
				continue
			}
			names = append(names, stem+".pack")
		}
		slices.Sort(names)
		return PackMeasurement{Count: len(names), PackNames: names}, nil
	}
	pDir := s.PackDir()
	if pDir == "" {
		var names []string
		for _, pf := range s.Packfiles() {
			if !pf.Keep() {
				names = append(names, pf.Name()+".pack")
			}
		}
		slices.Sort(names)
		return PackMeasurement{Count: len(names), PackNames: names}, nil
	}
	entries, err := os.ReadDir(pDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PackMeasurement{}, nil
		}
		return PackMeasurement{}, &object.StorageFailureError{Location: pDir, Cause: err}
	}
	var names []string
	for _, e := range entries {
		if err := checkContext(ctx); err != nil {
			return PackMeasurement{}, err
		}
		if e.IsDir() {
			continue
		}
		stem, ok := pack.ParseListedIdxFilename(s.format, e.Name(), true)
		if !ok {
			continue
		}
		if _, pErr := os.Stat(filepath.Join(pDir, stem+".pack")); pErr != nil {
			continue
		}
		if _, kErr := os.Stat(filepath.Join(pDir, stem+".keep")); kErr == nil {
			continue
		}
		names = append(names, stem+".pack")
	}
	slices.Sort(names)
	return PackMeasurement{Count: len(names), PackNames: names}, nil
}

// ParsePackFilename parses a canonical "pack-<hex>.<ext>" filename in format.
func ParsePackFilename(format object.Format, name string) (stem string, checksum object.ID, ext string, ok bool) {
	return pack.ParseFilename(format, name)
}
