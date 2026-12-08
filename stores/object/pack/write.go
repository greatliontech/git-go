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
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
)

type (
	// PackPublishOptions configures sidecars, thin-pack resolution, object-count
	// ceilings, and timestamps when publishing a packfile into [Store].
	PackPublishOptions struct {
		Keep, Promisor, WriteReverseIndex, AllowThin bool
		KeepReason                                   string
		PromisorRefs                                 []promisor.Ref
		CruftMtimes                                  map[object.ID]uint32
		BaseSource                                   object.Reader
		// MaxObjects optionally narrows the maximum object count admitted into a
		// published packfile; zero enforces the pack v2 format's structural
		// 32-bit entry ceiling (math.MaxUint32).
		MaxObjects uint64
		ModTime    time.Time
	}
	batchOverlayReader struct {
		base *Store
		byID map[object.ID]object.Object
	}
)

// DefaultPackPublishOptions returns standard [PackPublishOptions] with the pack
// v2 format's 32-bit object-count ceiling.
func DefaultPackPublishOptions() PackPublishOptions {
	return PackPublishOptions{
		MaxObjects: math.MaxUint32,
	}
}

func (r *batchOverlayReader) Format() object.Format { return r.base.Format() }
func (r *batchOverlayReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if _, ok := r.byID[id]; ok {
		return true, nil
	}
	return r.base.Has(ctx, id)
}
func (r *batchOverlayReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if o, ok := r.byID[id]; ok {
		return o, nil
	}
	return r.base.Object(ctx, id)
}
func (r *batchOverlayReader) ReadStoredEntry(ctx context.Context, id object.ID) (pack.StoredEntry, bool, error) {
	if _, ok := r.byID[id]; ok {
		return pack.StoredEntry{}, false, nil
	}
	return r.base.ReadStoredEntry(ctx, id)
}

// Persist encodes any objects in objs (and reachable in-memory objects) not yet
// held in s into a newly published packfile.
func (s *Store) Persist(ctx context.Context, objs ...object.Object) error {
	rootSet := make(map[object.ID]bool, len(objs))
	for _, obj := range objs {
		if obj == nil {
			panic("objpack: nil Object in Persist is misuse")
		}
		if !obj.Format().Valid() {
			return &object.InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != s.format {
			return &object.FormatMismatchError{Expected: s.format, Actual: obj.Format(), ID: obj.ID()}
		}
		if err := object.ValidateKind(obj.Kind()); err != nil {
			return err
		}
		rootSet[obj.ID()] = true
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed(); err != nil {
		return err
	}
	if s.packDir == "" && s.tree == nil {
		return &object.CapabilityUnavailableError{Capability: "pack-directory", Subject: "pack.Store.Persist"}
	}
	if len(objs) == 0 {
		return nil
	}
	var (
		byID        = make(map[object.ID]object.Object)
		ids         []object.ID
		mismatchIDs []object.ID
	)
	checkFormat := func(obj object.Object) error {
		if !obj.Format().Valid() {
			return &object.InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != s.format {
			return &object.FormatMismatchError{Expected: s.format, Actual: obj.Format(), ID: obj.ID()}
		}
		return nil
	}
	err := object.WalkObjectGraph(ctx, s, func(obj object.Object) error {
		if err := checkFormat(obj); err != nil {
			return err
		}
		present, match, vErr := object.VerifyObjectDigest(ctx, s.format, obj, rootSet[obj.ID()])
		if vErr != nil || !present {
			return vErr
		}
		if !match {
			mismatchIDs = append(mismatchIDs, obj.ID())
		}
		byID[obj.ID()] = obj
		ids = append(ids, obj.ID())
		return nil
	}, func(obj object.Object, alreadyHeld bool) error {
		if err := checkFormat(obj); err != nil {
			return err
		}
		id := obj.ID()
		if !alreadyHeld {
			prev, ok := byID[id]
			if !ok {
				return nil
			}
			return object.CompareObjects(ctx, s.format, obj, prev, rootSet[id])
		}
		heldObj, oErr := s.Object(ctx, id)
		if oErr != nil {
			return oErr
		}
		return object.CompareObjects(ctx, s.format, obj, heldObj, rootSet[id])
	}, objs...)
	if err != nil {
		return err
	}
	if len(mismatchIDs) > 0 {
		return &object.CorruptError{ID: mismatchIDs[0]}
	}
	if len(ids) == 0 {
		return nil
	}
	_, err = s.WriteAndPublishPackWithOptions(ctx, &batchOverlayReader{base: s, byID: byID}, ids, pack.DefaultWriteOptions(), PackPublishOptions{WriteReverseIndex: s.writeReverseIndex})
	return err
}

func checkMaxObjects(count, maxObjs uint64, reason string) error {
	if limit := cmp.Or(maxObjs, uint64(math.MaxUint32)); count > limit {
		return &pack.WritingOverflowError{Count: count, Limit: limit, Reason: reason}
	}
	return nil
}

type noCloseTempSink struct {
	*lockfile.TempFile
}

func (noCloseTempSink) Close() error { return nil }

func classifyIngestStreamErr(err error) error {
	if err == nil ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, object.ErrStorageFailure) ||
		errors.Is(err, object.ErrCorrupt) ||
		errors.Is(err, pack.ErrInvalid) ||
		errors.Is(err, pack.ErrLimitExceeded) {
		return err
	}
	return &object.StorageFailureError{Cause: err}
}

type ingestStreamReader struct {
	r io.Reader
}

func (r *ingestStreamReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	return n, classifyIngestStreamErr(err)
}

type seekableIngestStreamReader struct {
	rs io.ReadSeeker
}

func (r *seekableIngestStreamReader) Read(p []byte) (int, error) {
	n, err := r.rs.Read(p)
	return n, classifyIngestStreamErr(err)
}

func (r *seekableIngestStreamReader) Seek(offset int64, whence int) (int64, error) {
	pos, err := r.rs.Seek(offset, whence)
	return pos, classifyIngestStreamErr(err)
}

type byteIngestStreamReader struct {
	r  io.Reader
	br io.ByteReader
}

func (r *byteIngestStreamReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	return n, classifyIngestStreamErr(err)
}

func (r *byteIngestStreamReader) ReadByte() (byte, error) {
	b, err := r.br.ReadByte()
	return b, classifyIngestStreamErr(err)
}

func wrapIngestStreamReader(r io.Reader) io.Reader {
	if rs, ok := r.(io.ReadSeeker); ok {
		return &seekableIngestStreamReader{rs: rs}
	}
	if br, ok := r.(io.ByteReader); ok {
		return &byteIngestStreamReader{r: r, br: br}
	}
	return &ingestStreamReader{r: r}
}

type prefixIngestReader struct {
	prefix []byte
	pos    int
	r      io.Reader
	br     io.ByteReader
}

func (p *prefixIngestReader) Read(dst []byte) (int, error) {
	if p.pos < len(p.prefix) {
		n := copy(dst, p.prefix[p.pos:])
		p.pos += n
		return n, nil
	}
	return p.r.Read(dst)
}

func (p *prefixIngestReader) ReadByte() (byte, error) {
	if p.pos < len(p.prefix) {
		b := p.prefix[p.pos]
		p.pos++
		return b, nil
	}
	if p.br != nil {
		return p.br.ReadByte()
	}
	var one [1]byte
	for {
		n, err := p.r.Read(one[:])
		if n > 0 {
			return one[0], nil
		}
		if err != nil {
			return 0, err
		}
	}
}

func (s *Store) createStagedPackTemp(ctx context.Context, prefix string) (*lockfile.TempFile, error) {
	if s.packDir == "" {
		return nil, &object.StorageFailureError{Cause: errors.New("empty pack directory")}
	}
	tmp, err := lockfile.CreateTemp(ctx, s.packDir, prefix, lockfile.TempOptions{
		Perm:          s.sharedPerm,
		BaseMode:      0o444,
		ReadOnlyFinal: true,
		CreateParents: true,
	})
	return tmp, mapPackLockfileErr(s.packDir, err)
}

// IngestPack streams a packfile from r, verifies and indexes its entries
// (resolving thin bases when opts.AllowThin is set), and atomically publishes it
// into s.
func (s *Store) IngestPack(ctx context.Context, r io.Reader, opts PackPublishOptions) (*Packfile, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed(); err != nil {
		return nil, err
	}
	wrappedR := wrapIngestStreamReader(r)
	var hdr [pack.HeaderSize]byte
	var streamR io.Reader
	if wrs, ok := wrappedR.(*seekableIngestStreamReader); ok {
		if startOff, sErr := wrs.Seek(0, io.SeekCurrent); sErr == nil {
			nHdr, hdrReadErr := io.ReadFull(wrs, hdr[:])
			if hdrReadErr != nil && !errors.Is(hdrReadErr, io.EOF) && !errors.Is(hdrReadErr, io.ErrUnexpectedEOF) {
				return nil, hdrReadErr
			}
			if nHdr == pack.HeaderSize {
				if _, hdrCount, hErr := pack.DecodeHeader(hdr[:]); hErr == nil {
					if err := checkMaxObjects(uint64(hdrCount), opts.MaxObjects, "incoming pack object count exceeds limit"); err != nil {
						return nil, err
					}
				}
			}
			if _, sErr := wrs.Seek(startOff, io.SeekStart); sErr != nil {
				return nil, sErr
			}
			streamR = wrs
		}
	}
	if streamR == nil {
		nHdr, hdrReadErr := io.ReadFull(wrappedR, hdr[:])
		if hdrReadErr != nil && !errors.Is(hdrReadErr, io.EOF) && !errors.Is(hdrReadErr, io.ErrUnexpectedEOF) {
			return nil, hdrReadErr
		}
		if nHdr == pack.HeaderSize {
			if _, hdrCount, hErr := pack.DecodeHeader(hdr[:]); hErr == nil {
				if err := checkMaxObjects(uint64(hdrCount), opts.MaxObjects, "incoming pack object count exceeds limit"); err != nil {
					return nil, err
				}
			}
		}
		br, _ := wrappedR.(io.ByteReader)
		if br != nil {
			streamR = &prefixIngestReader{prefix: hdr[:nHdr], r: wrappedR, br: br}
		} else {
			streamR = io.MultiReader(bytes.NewReader(hdr[:nHdr]), wrappedR)
		}
	}

	var (
		stagedPack  *lockfile.TempFile
		scratchPack *lockfile.TempFile
		backing     pack.BackingStorage
		fallbackBuf bytes.Buffer
		ingestR     io.Reader
		fixedDest   pack.RandomAccessStorage
	)
	defer func() {
		if stagedPack != nil {
			_ = stagedPack.Cleanup()
		}
		if scratchPack != nil {
			_ = scratchPack.Cleanup()
		}
	}()
	if sp, spErr := s.createStagedPackTemp(ctx, "pack"); spErr == nil {
		stagedPack = sp
		ingestR = streamR
		fixedDest = stagedPack
		if sc, scErr := s.createStagedPackTemp(ctx, "ingest"); scErr == nil {
			scratchPack = sc
			backing = pack.NewFileBackingStorage(scratchPack)
		}
	} else if errors.Is(spErr, context.Canceled) || errors.Is(spErr, context.DeadlineExceeded) {
		return nil, spErr
	} else {
		ingestR = io.TeeReader(streamR, &fallbackBuf)
	}

	var baseSource object.Reader
	if opts.AllowThin {
		baseSource = cmp.Or(opts.BaseSource, s.baseRead, object.Reader(s))
	}
	ingRes, err := pack.Ingest(ctx, s.format, ingestR, pack.IngestOptions{
		BaseSource:    baseSource,
		AllowThin:     opts.AllowThin,
		RecordEntries: false,
		FixThin:       opts.AllowThin,
		Backing:       backing,
		FixedThinDest: fixedDest,
	})
	if err != nil {
		return nil, err
	}
	if err := checkMaxObjects(uint64(len(ingRes.Entries)), opts.MaxObjects, "self-contained pack object count exceeds 2^32 - 1"); err != nil {
		return nil, err
	}
	idxEntries := make([]pack.IndexEntry, len(ingRes.Entries))
	for i, e := range ingRes.Entries {
		idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	if stagedPack != nil {
		stagedSize := cmp.Or(ingRes.FixedThinSize, ingRes.ConsumedBytes)
		return s.publishStagedPack(ctx, stagedPack, stagedSize, nil, idxEntries, ingRes.PackChecksum, opts)
	}
	packBytes := fallbackBuf.Bytes()[:ingRes.ConsumedBytes]
	if len(ingRes.FixedThinPack) > 0 {
		packBytes = ingRes.FixedThinPack
	}
	return s.publishStagedPack(ctx, nil, uint64(len(packBytes)), packBytes, idxEntries, ingRes.PackChecksum, opts)
}

// PublishPackBytes ingests, indexes, and publishes raw packBytes into s.
func (s *Store) PublishPackBytes(ctx context.Context, packBytes []byte, opts PackPublishOptions) (*Packfile, error) {
	return s.IngestPack(ctx, bytes.NewReader(packBytes), opts)
}

func toPublishOptions(spec repack.PackPublishSpec) PackPublishOptions {
	return PackPublishOptions{
		Keep:              spec.Keep,
		KeepReason:        spec.KeepReason,
		Promisor:          spec.Promisor,
		PromisorRefs:      spec.PromisorRefs,
		WriteReverseIndex: spec.WriteReverseIndex,
		CruftMtimes:       spec.CruftMtimes,
		ModTime:           spec.ModTime,
	}
}

// WriteAndPublishPack writes and publishes a single packfile with explicit
// [pack.WriteOptions] and [repack.PackPublishSpec], satisfying [repack.PackBrick].
func (s *Store) WriteAndPublishPack(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec repack.PackPublishSpec) (repack.HostPack, error) {
	pf, err := s.WriteAndPublishPackWithOptions(ctx, src, ids, wOpts, toPublishOptions(spec))
	if err != nil {
		return repack.HostPack{}, err
	}
	return pf.HostPack(), nil
}

// WriteSplitPacks writes and publishes size-split packfiles, satisfying [repack.PackBrick].
func (s *Store) WriteSplitPacks(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, spec repack.PackPublishSpec) ([]repack.HostPack, error) {
	if _, err := pack.ValidateWriteOptions(ctx, src, ids, wOpts); err != nil {
		return nil, err
	}
	if err := s.checkClosed(); err != nil {
		return nil, err
	}
	pOpts := toPublishOptions(spec)
	if s.tree != nil || s.packDir == "" {
		splitRes, err := pack.WriteSplit(ctx, src, ids, wOpts)
		if err != nil {
			return nil, err
		}
		out := make([]repack.HostPack, 0, len(splitRes.Packs))
		for _, wRes := range splitRes.Packs {
			idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
			for i, e := range wRes.Entries {
				idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
			}
			pf, pErr := s.publishStagedPack(ctx, nil, uint64(len(wRes.PackBytes)), wRes.PackBytes, idxEntries, wRes.PackChecksum, pOpts)
			if pErr != nil {
				return nil, pErr
			}
			out = append(out, pf.HostPack())
		}
		return out, nil
	}

	var stagedPacks []*lockfile.TempFile
	defer func() {
		for _, sp := range stagedPacks {
			if sp != nil {
				_ = sp.Cleanup()
			}
		}
	}()
	streamRes, err := pack.WriteSplitTo(ctx, func(_ int) (io.WriteCloser, error) {
		sp, tErr := s.createStagedPackTemp(ctx, "pack")
		if tErr != nil {
			return nil, tErr
		}
		stagedPacks = append(stagedPacks, sp)
		return noCloseTempSink{TempFile: sp}, nil
	}, src, ids, wOpts)
	if err != nil {
		return nil, err
	}
	out := make([]repack.HostPack, 0, len(streamRes))
	for i, wRes := range streamRes {
		idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
		for j, e := range wRes.Entries {
			idxEntries[j] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
		}
		pf, pErr := s.publishStagedPack(ctx, stagedPacks[i], wRes.ByteCount, nil, idxEntries, wRes.PackChecksum, pOpts)
		if pErr != nil {
			return nil, pErr
		}
		out = append(out, pf.HostPack())
	}
	return out, nil
}

// BumpPackModTime advances stem's .pack modification time to at least minTime,
// satisfying [repack.ModTimeBumper].
func (s *Store) BumpPackModTime(ctx context.Context, stem string, minTime time.Time) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed(); err != nil {
		return err
	}
	for _, pf := range s.Packfiles() {
		if pf.Name() != stem {
			continue
		}
		newAge := minTime
		if !newAge.After(pf.CreatedAt()) {
			newAge = object.RefreshAge(pf.CreatedAt(), minTime, s.clock.Step())
		}
		if s.tree != nil {
			raw, rErr := s.tree.ReadFile(ctx, pf.PackPath())
			if rErr != nil {
				return translatePackTreeErr(pf.PackPath(), rErr)
			}
			if pErr := s.tree.PublishFile(ctx, pf.PackPath(), raw, filetree.WriteOptions{
				ReadOnly: true,
				ModTime:  newAge,
			}); pErr != nil {
				return translatePackTreeErr(pf.PackPath(), pErr)
			}
		} else if err := mapPackLockfileErr(pf.PackPath(), lockfile.UpdateFileModTimePrivate(ctx, pf.PackPath(), newAge, s.sharedPerm)); err != nil {
			return err
		}
		s.WithPackModTime(stem, newAge)
		s.notifyChange()
		break
	}
	return nil
}

// WriteAndPublishPackWithOptions writes and publishes a single packfile with
// explicit [pack.WriteOptions] and [PackPublishOptions], returning the loaded [*Packfile].
func (s *Store) WriteAndPublishPackWithOptions(ctx context.Context, src object.Reader, ids []object.ID, wOpts pack.WriteOptions, opts PackPublishOptions) (*Packfile, error) {
	if wOpts.MaxPackSize > 0 {
		return nil, &pack.InvalidOptionsError{
			Field:  "MaxPackSize",
			Value:  fmt.Sprintf("%d", wOpts.MaxPackSize),
			Reason: "single-pack write does not accept MaxPackSize > 0; use WriteSplitPacks",
		}
	}
	if _, err := pack.ValidateWriteOptions(ctx, src, ids, wOpts); err != nil {
		return nil, err
	}
	if err := s.checkClosed(); err != nil {
		return nil, err
	}
	if s.tree != nil || s.packDir == "" {
		wRes, err := pack.Write(ctx, src, ids, wOpts)
		if err != nil {
			return nil, err
		}
		idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
		for i, e := range wRes.Entries {
			idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
		}
		return s.publishStagedPack(ctx, nil, uint64(len(wRes.PackBytes)), wRes.PackBytes, idxEntries, wRes.PackChecksum, opts)
	}
	ws, err := pack.OpenWriter(ctx, src, ids, wOpts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ws.Close() }()

	stagedPack, err := s.createStagedPackTemp(ctx, "pack")
	if err != nil {
		return nil, err
	}
	defer func() { _ = stagedPack.Cleanup() }()

	var stagedSize uint64
	var buf [32 * 1024]byte
	for {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		n, rErr := ws.Read(buf[:])
		if n > 0 {
			if _, wErr := stagedPack.Write(buf[:n]); wErr != nil {
				return nil, mapPackLockfileErr(stagedPack.Path(), wErr)
			}
			stagedSize += uint64(n)
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return nil, rErr
		}
	}
	if err := ws.Close(); err != nil {
		return nil, err
	}
	written := ws.WrittenEntries()
	idxEntries := make([]pack.IndexEntry, len(written))
	for i, e := range written {
		idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	return s.publishStagedPack(ctx, stagedPack, stagedSize, nil, idxEntries, ws.PackChecksum(), opts)
}

func formatKeepData(reason string) []byte {
	if reason == "" {
		return nil
	}
	return []byte(strings.TrimSuffix(reason, "\n") + "\n")
}

// PublishIndexedPack verifies pre-indexed self-contained packBytes against
// idxEntries and packChecksum and atomically publishes the pack and sidecars into s.
func (s *Store) PublishIndexedPack(ctx context.Context, packBytes []byte, idxEntries []pack.IndexEntry, packChecksum object.ID, opts PackPublishOptions) (*Packfile, error) {
	if ctx == nil {
		panic("objpack: nil context.Context in PublishIndexedPack is misuse")
	}
	if !packChecksum.IsSet() || !packChecksum.Format().Valid() {
		return nil, &object.InvalidIDError{Format: packChecksum.Format()}
	}
	if packChecksum.Format() != s.format {
		return nil, &object.FormatMismatchError{
			Expected: s.format,
			Actual:   packChecksum.Format(),
			ID:       packChecksum,
		}
	}
	if err := checkMaxObjects(uint64(len(idxEntries)), opts.MaxObjects, "self-contained pack object count exceeds 2^32 - 1"); err != nil {
		return nil, err
	}
	ingRes, err := pack.Ingest(object.WithoutPromisorFetch(ctx), s.format, bytes.NewReader(packBytes), pack.IngestOptions{
		BaseSource:    cmp.Or(opts.BaseSource, s.baseRead, object.Reader(s)),
		RecordEntries: false,
	})
	if err != nil {
		return nil, err
	}
	if uint64(len(packBytes)) != ingRes.ConsumedBytes {
		return nil, &pack.InvalidError{Reason: "pack byte slice has trailing unconsumed bytes"}
	}
	if err := checkMaxObjects(uint64(len(ingRes.Entries)), opts.MaxObjects, "self-contained pack object count exceeds 2^32 - 1"); err != nil {
		return nil, err
	}
	if packChecksum != ingRes.PackChecksum {
		return nil, &pack.InvalidError{Reason: "supplied pack checksum disagrees with ingested pack trailer"}
	}
	if !pack.IndexEntriesMatchReceived(idxEntries, ingRes.Entries) {
		return nil, &pack.InvalidError{Reason: "supplied index entries disagree with ingested pack entries"}
	}
	return s.publishStagedPack(ctx, nil, uint64(len(packBytes)), packBytes, idxEntries, packChecksum, opts)
}

// PublishIndexedPackStream streams a self-contained pack from r into a staged
// packfile, verifies its trailer checksum and entry table against idxEntries,
// and publishes the pack and its sidecars without buffering the pack in memory.
func (s *Store) PublishIndexedPackStream(ctx context.Context, r io.Reader, idxEntries []pack.IndexEntry, packChecksum object.ID, opts PackPublishOptions) (*Packfile, error) {
	if ctx == nil {
		panic("objpack: nil context.Context in PublishIndexedPackStream is misuse")
	}
	if r == nil {
		panic("objpack: nil io.Reader in PublishIndexedPackStream is misuse")
	}
	if !packChecksum.IsSet() || !packChecksum.Format().Valid() {
		return nil, &object.InvalidIDError{Format: packChecksum.Format()}
	}
	if packChecksum.Format() != s.format {
		return nil, &object.FormatMismatchError{
			Expected: s.format,
			Actual:   packChecksum.Format(),
			ID:       packChecksum,
		}
	}
	if err := checkMaxObjects(uint64(len(idxEntries)), opts.MaxObjects, "self-contained pack object count exceeds 2^32 - 1"); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed(); err != nil {
		return nil, err
	}
	wrappedR := wrapIngestStreamReader(r)
	if s.tree != nil || s.packDir == "" {
		packBytes, err := io.ReadAll(wrappedR)
		if err != nil {
			return nil, err
		}
		return s.PublishIndexedPack(ctx, packBytes, idxEntries, packChecksum, opts)
	}

	stagedPack, err := s.createStagedPackTemp(ctx, "pack")
	if err != nil {
		return nil, err
	}
	defer func() { _ = stagedPack.Cleanup() }()

	var (
		scratchPack *lockfile.TempFile
		backing     pack.BackingStorage
	)
	if sc, scErr := s.createStagedPackTemp(ctx, "ingest"); scErr == nil {
		scratchPack = sc
		defer func() { _ = scratchPack.Cleanup() }()
		backing = pack.NewFileBackingStorage(scratchPack)
	}

	ingRes, err := pack.Ingest(object.WithoutPromisorFetch(ctx), s.format, wrappedR, pack.IngestOptions{
		BaseSource:    cmp.Or(opts.BaseSource, s.baseRead, object.Reader(s)),
		RecordEntries: false,
		Backing:       backing,
		FixedThinDest: stagedPack,
	})
	if err != nil {
		return nil, err
	}
	var extra [1]byte
	if nExtra, extraErr := wrappedR.Read(extra[:]); nExtra > 0 {
		return nil, &pack.InvalidError{Reason: "pack stream has trailing unconsumed bytes"}
	} else if extraErr != nil && !errors.Is(extraErr, io.EOF) {
		return nil, extraErr
	}
	if err := checkMaxObjects(uint64(len(ingRes.Entries)), opts.MaxObjects, "self-contained pack object count exceeds 2^32 - 1"); err != nil {
		return nil, err
	}
	if packChecksum != ingRes.PackChecksum {
		return nil, &pack.InvalidError{Reason: "supplied pack checksum disagrees with ingested pack trailer"}
	}
	if !pack.IndexEntriesMatchReceived(idxEntries, ingRes.Entries) {
		return nil, &pack.InvalidError{Reason: "supplied index entries disagree with ingested pack entries"}
	}
	return s.publishStagedPack(ctx, stagedPack, ingRes.ConsumedBytes, nil, idxEntries, packChecksum, opts)
}

func (s *Store) publishStagedPack(ctx context.Context, stagedPack *lockfile.TempFile, stagedSize uint64, packBytes []byte, idxEntries []pack.IndexEntry, packChecksum object.ID, opts PackPublishOptions) (*Packfile, error) {
	if err := s.checkClosed(); err != nil {
		return nil, err
	}
	if err := checkMaxObjects(uint64(len(idxEntries)), opts.MaxObjects, "self-contained pack object count exceeds 2^32 - 1"); err != nil {
		return nil, err
	}
	var idxBytes []byte
	var err error
	if s.indexVersion == 1 {
		idxBytes, err = pack.EncodeIndexV1(s.format, idxEntries, packChecksum)
	} else {
		idxBytes, err = pack.EncodeIndexV2(s.format, idxEntries, packChecksum)
	}
	if err != nil {
		return nil, err
	}
	decodedIdx, err := pack.DecodeIndex(s.format, idxBytes)
	if err != nil {
		return nil, err
	}
	var revBytes, mtimesBytes, promisorBytes []byte
	if opts.WriteReverseIndex || s.writeReverseIndex {
		if revBytes, err = pack.EncodeReverseIndex(decodedIdx); err != nil {
			return nil, err
		}
	}
	if len(opts.CruftMtimes) > 0 {
		agesMap := make(map[object.ID]time.Time, len(opts.CruftMtimes))
		for id, epoch := range opts.CruftMtimes {
			agesMap[id] = time.Unix(int64(epoch), 0).UTC()
		}
		if mtimesBytes, err = pack.EncodeMtimes(decodedIdx, agesMap, s.clock.Now()); err != nil {
			return nil, err
		}
	}
	if opts.Promisor {
		if promisorBytes, err = promisor.FormatFile(s.format, opts.PromisorRefs); err != nil {
			return nil, err
		}
	}
	if s.tree != nil {
		return s.publishTreePack(ctx, packBytes, idxBytes, revBytes, mtimesBytes, promisorBytes, decodedIdx, packChecksum, opts)
	}
	if err := fsio.EnsureDir(s.packDir, s.sharedPerm); err != nil {
		return nil, &object.StorageFailureError{Cause: err}
	}
	stem := "pack-" + packChecksum.String()
	packPath, idxPath := filepath.Join(s.packDir, stem+".pack"), filepath.Join(s.packDir, stem+".idx")
	if _, idxStatErr := os.Stat(idxPath); idxStatErr == nil {
		return s.installAlreadyListedPack(ctx, stem, packPath, idxPath, stagedPack, stagedSize, packBytes, decodedIdx, revBytes, opts, promisorBytes)
	}
	var unlockPack func()
	if _, packStatErr := os.Stat(packPath); packStatErr == nil {
		unlock, lErr := s.acquireUnlistedPackLock(packPath)
		if lErr != nil {
			return nil, lErr
		}
		unlockPack = unlock
		defer func() {
			if unlockPack != nil {
				unlockPack()
			}
		}()
		if _, idxStatErr := os.Stat(idxPath); idxStatErr == nil {
			return s.installAlreadyListedPack(ctx, stem, packPath, idxPath, stagedPack, stagedSize, packBytes, decodedIdx, revBytes, opts, promisorBytes)
		}
	}
	modTime := cmp.Or(opts.ModTime, s.clock.Now())
	if stagedPack != nil {
		stagedPack.SetInitialModTime(modTime)
		if err := mapPackLockfileErr(packPath, stagedPack.Publish(ctx, packPath)); err != nil {
			return nil, err
		}
	} else {
		if err := WritePackFileAtomically(ctx, packPath, packBytes, s.sharedPerm, modTime, false); err != nil {
			return nil, err
		}
	}
	if err := fsio.SyncDir(s.packDir); err != nil {
		return nil, &object.StorageFailureError{Location: s.packDir, Cause: err}
	}
	stemPath := filepath.Join(s.packDir, stem)
	writeSidecar := func(ext string, keep bool, data []byte, writable bool) error {
		if !keep {
			if _, rmErr := removePackHostFile(stemPath + ext); rmErr != nil {
				return &object.StorageFailureError{Location: stemPath + ext, Cause: rmErr}
			}
			return nil
		}
		return WritePackFileAtomically(ctx, stemPath+ext, data, s.sharedPerm, modTime, writable)
	}
	if err := writeSidecar(".keep", opts.Keep, formatKeepData(opts.KeepReason), true); err != nil {
		return nil, err
	}
	if err := writeSidecar(".promisor", opts.Promisor, promisorBytes, true); err != nil {
		return nil, err
	}
	if err := writeSidecar(".mtimes", len(mtimesBytes) > 0, mtimesBytes, false); err != nil {
		return nil, err
	}
	if err := writeSidecar(".rev", len(revBytes) > 0, revBytes, false); err != nil {
		return nil, err
	}
	if _, rmErr := removePackHostFile(stemPath + ".bitmap"); rmErr != nil {
		return nil, &object.StorageFailureError{Location: stemPath + ".bitmap", Cause: rmErr}
	}
	if err := fsio.SyncDir(s.packDir); err != nil {
		return nil, &object.StorageFailureError{Cause: err}
	}
	if err := WritePackFileAtomically(ctx, idxPath, idxBytes, s.sharedPerm, modTime, false); err != nil {
		return nil, err
	}
	return s.syncAndRescanPack(ctx, stem, idxPath, true, &unlockPack)
}

func (s *Store) syncAndRescanPack(ctx context.Context, stem, idxPath string, renameCompleted bool, unlockPack *func()) (*Packfile, error) {
	pDir := filepath.Dir(idxPath)
	syncFn := fsio.SyncDir
	if s.syncDir != nil {
		syncFn = s.syncDir
	}
	if err := syncFn(pDir); err != nil {
		return nil, &object.OutcomeUnknownError{Subject: idxPath, RenameCompleted: renameCompleted, Cause: err}
	}
	if unlockPack != nil && *unlockPack != nil {
		(*unlockPack)()
		*unlockPack = nil
	}
	if err := s.Rescan(context.WithoutCancel(ctx)); err != nil {
		return nil, err
	}
	s.notifyChange()
	for _, pf := range s.Packfiles() {
		if pf.name == stem {
			return pf, nil
		}
	}
	return nil, &object.StorageFailureError{Cause: fmt.Errorf("published pack %s not found after rescan", stem)}
}

func verifyExistingPackMatchesStaged(packPath string, stagedPack *lockfile.TempFile, stagedSize uint64, packBytes []byte) error {
	f, err := fsio.OpenSharedRead(packPath)
	if err != nil {
		return &object.StorageFailureError{Cause: err}
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return &object.StorageFailureError{Cause: err}
	}
	if uint64(fi.Size()) != stagedSize {
		return &object.CorruptError{Location: packPath, Detail: "already-listed pack has different bytes"}
	}
	var diskBuf, stagedBuf [32 * 1024]byte
	for off := uint64(0); off < stagedSize; {
		chunk := int(min(uint64(len(diskBuf)), stagedSize-off))
		if _, err := io.ReadFull(f, diskBuf[:chunk]); err != nil {
			return &object.StorageFailureError{Cause: err}
		}
		if stagedPack != nil {
			if _, err := stagedPack.ReadAt(stagedBuf[:chunk], int64(off)); err != nil && !errors.Is(err, io.EOF) {
				return mapPackLockfileErr(stagedPack.Path(), err)
			}
			if !bytes.Equal(diskBuf[:chunk], stagedBuf[:chunk]) {
				return &object.CorruptError{Location: packPath, Detail: "already-listed pack has different bytes"}
			}
		} else if !bytes.Equal(diskBuf[:chunk], packBytes[off:off+uint64(chunk)]) {
			return &object.CorruptError{Location: packPath, Detail: "already-listed pack has different bytes"}
		}
		off += uint64(chunk)
	}
	return nil
}

func (s *Store) installAlreadyListedPack(ctx context.Context, stem, packPath, idxPath string, stagedPack *lockfile.TempFile, stagedSize uint64, packBytes []byte, decodedIdx *pack.Index, revBytes []byte, opts PackPublishOptions, promisorBytes []byte) (*Packfile, error) {
	if err := verifyExistingPackMatchesStaged(packPath, stagedPack, stagedSize, packBytes); err != nil {
		return nil, err
	}
	var err error
	stemPath, modTime := filepath.Join(filepath.Dir(packPath), stem), cmp.Or(opts.ModTime, s.clock.Now())
	writeIfMissing := func(ext string, cond bool, data []byte) error {
		if !cond {
			return nil
		}
		if _, sErr := os.Stat(stemPath + ext); errors.Is(sErr, os.ErrNotExist) {
			return WritePackFileAtomically(ctx, stemPath+ext, data, s.sharedPerm, modTime, true)
		}
		return nil
	}
	if err := writeIfMissing(".keep", opts.Keep, formatKeepData(opts.KeepReason)); err != nil {
		return nil, err
	}
	if err := writeIfMissing(".rev", len(revBytes) > 0, revBytes); err != nil {
		return nil, err
	}
	if opts.Promisor {
		promPath := stemPath + ".promisor"
		if _, existingPromBytes, pErr := fsio.ReadNonDir(promPath); errors.Is(pErr, os.ErrNotExist) {
			if err := WritePackFileAtomically(ctx, promPath, promisorBytes, s.sharedPerm, modTime, true); err != nil {
				return nil, err
			}
		} else if pErr == nil && len(opts.PromisorRefs) > 0 {
			mergedBytes, fErr := promisor.FormatFile(s.format, promisor.UnionRefs(promisor.ParseFile(s.format, existingPromBytes), opts.PromisorRefs))
			if fErr != nil {
				return nil, fErr
			}
			if !bytes.Equal(existingPromBytes, mergedBytes) {
				if err := WritePackFileAtomically(ctx, promPath, mergedBytes, s.sharedPerm, modTime, true); err != nil {
					return nil, err
				}
			}
		} else if pErr != nil {
			return nil, &object.StorageFailureError{Cause: pErr}
		}
	}
	packFi, packStatErr := os.Stat(packPath)
	mtimesPath := stemPath + ".mtimes"
	_, existingMtimesBytes, existingMtimesErr := fsio.ReadNonDir(mtimesPath)
	var existingEpochs []uint32
	if existingMtimesErr == nil {
		if existingEpochs, err = pack.DecodeMtimes(decodedIdx, existingMtimesBytes); err != nil {
			return nil, &object.CorruptError{Location: mtimesPath, Detail: err.Error()}
		}
	} else if !errors.Is(existingMtimesErr, os.ErrNotExist) {
		return nil, &object.StorageFailureError{Cause: existingMtimesErr}
	}
	if len(opts.CruftMtimes) > 0 || existingMtimesErr == nil {
		var fallbackEpoch uint32
		if len(opts.CruftMtimes) > 0 && packStatErr == nil {
			fallbackEpoch = uint32(max(0, min(packFi.ModTime().Unix(), math.MaxUint32)))
		} else if len(opts.CruftMtimes) == 0 {
			fallbackEpoch = uint32(max(0, min(modTime.Unix(), math.MaxUint32)))
		}
		idxCount := decodedIdx.Count()
		mergedAges := make(map[object.ID]time.Time, idxCount)
		for i := range idxCount {
			entry := decodedIdx.Entry(i)
			curEpoch := fallbackEpoch
			if i < len(existingEpochs) {
				curEpoch = max(existingEpochs[i], curEpoch)
			}
			curEpoch = max(curEpoch, opts.CruftMtimes[entry.ID])
			mergedAges[entry.ID] = time.Unix(int64(curEpoch), 0).UTC()
		}
		mergedMtimesBytes, encErr := pack.EncodeMtimes(decodedIdx, mergedAges, s.clock.Now())
		if encErr != nil {
			return nil, encErr
		}
		if existingMtimesErr != nil || !bytes.Equal(existingMtimesBytes, mergedMtimesBytes) {
			if err := WritePackFileAtomically(ctx, mtimesPath, mergedMtimesBytes, s.sharedPerm, modTime, true); err != nil {
				return nil, err
			}
		}
	}
	if len(opts.CruftMtimes) == 0 && packStatErr == nil && modTime.After(packFi.ModTime()) {
		if err := mapPackLockfileErr(packPath, lockfile.UpdateFileModTimePrivate(ctx, packPath, modTime, s.sharedPerm)); err != nil {
			return nil, err
		}
	}
	return s.syncAndRescanPack(ctx, stem, idxPath, false, nil)
}

func (s *Store) publishTreePack(ctx context.Context, packBytes, idxBytes, revBytes, mtimesBytes, promisorBytes []byte, decodedIdx *pack.Index, packChecksum object.ID, opts PackPublishOptions) (*Packfile, error) {
	stem := "pack-" + packChecksum.String()
	packPath, idxPath := stem+".pack", stem+".idx"
	modTime := cmp.Or(opts.ModTime, s.clock.Now())
	pubTreeFile := func(rel string, data []byte, writable bool) error {
		err := s.tree.PublishFile(ctx, rel, data, filetree.WriteOptions{
			ReadOnly: !writable,
			ModTime:  modTime,
		})
		return translatePackTreeErr(rel, err)
	}
	isTreeMissing := func(err error) bool {
		return errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist)
	}
	rescanPublished := func() (*Packfile, error) {
		if err := s.Rescan(context.WithoutCancel(ctx)); err != nil {
			return nil, err
		}
		s.notifyChange()
		for _, pf := range s.Packfiles() {
			if pf.name == stem {
				return pf, nil
			}
		}
		return nil, &object.StorageFailureError{Cause: fmt.Errorf("published pack %s not found after rescan", stem)}
	}
	if _, idxStatErr := s.tree.Lstat(ctx, idxPath); idxStatErr == nil {
		existingPack, rErr := s.tree.ReadFile(ctx, packPath)
		if rErr != nil {
			return nil, translatePackTreeErr(packPath, rErr)
		}
		if !bytes.Equal(existingPack, packBytes) {
			return nil, &object.CorruptError{Location: packPath, Detail: "already-listed pack has different bytes"}
		}
		writeIfMissing := func(ext string, cond bool, data []byte, writable bool) error {
			if !cond {
				return nil
			}
			rel := stem + ext
			if _, sErr := s.tree.Lstat(ctx, rel); isTreeMissing(sErr) {
				return pubTreeFile(rel, data, writable)
			} else if sErr != nil {
				return translatePackTreeErr(rel, sErr)
			}
			return nil
		}
		if err := writeIfMissing(".keep", opts.Keep, formatKeepData(opts.KeepReason), true); err != nil {
			return nil, err
		}
		if err := writeIfMissing(".rev", len(revBytes) > 0, revBytes, false); err != nil {
			return nil, err
		}
		if opts.Promisor {
			promRel := stem + ".promisor"
			if existingPromBytes, pErr := s.tree.ReadFile(ctx, promRel); isTreeMissing(pErr) {
				if err := pubTreeFile(promRel, promisorBytes, true); err != nil {
					return nil, err
				}
			} else if pErr == nil && len(opts.PromisorRefs) > 0 {
				mergedBytes, fErr := promisor.FormatFile(s.format, promisor.UnionRefs(promisor.ParseFile(s.format, existingPromBytes), opts.PromisorRefs))
				if fErr != nil {
					return nil, fErr
				}
				if !bytes.Equal(existingPromBytes, mergedBytes) {
					if err := pubTreeFile(promRel, mergedBytes, true); err != nil {
						return nil, err
					}
				}
			} else if pErr != nil {
				return nil, translatePackTreeErr(promRel, pErr)
			}
		}
		packInfo, packStatErr := s.tree.Lstat(ctx, packPath)
		mtimesRel := stem + ".mtimes"
		existingMtimesBytes, existingMtimesErr := s.tree.ReadFile(ctx, mtimesRel)
		var existingEpochs []uint32
		if existingMtimesErr == nil {
			var err error
			if existingEpochs, err = pack.DecodeMtimes(decodedIdx, existingMtimesBytes); err != nil {
				return nil, &object.CorruptError{Location: mtimesRel, Detail: err.Error()}
			}
		} else if !isTreeMissing(existingMtimesErr) {
			return nil, translatePackTreeErr(mtimesRel, existingMtimesErr)
		}
		if len(opts.CruftMtimes) > 0 || existingMtimesErr == nil {
			var fallbackEpoch uint32
			if len(opts.CruftMtimes) > 0 && packStatErr == nil {
				fallbackEpoch = uint32(max(0, min(packInfo.ModTime.Unix(), math.MaxUint32)))
			} else if len(opts.CruftMtimes) == 0 {
				fallbackEpoch = uint32(max(0, min(modTime.Unix(), math.MaxUint32)))
			}
			idxCount := decodedIdx.Count()
			mergedAges := make(map[object.ID]time.Time, idxCount)
			for i := range idxCount {
				entry := decodedIdx.Entry(i)
				curEpoch := fallbackEpoch
				if i < len(existingEpochs) {
					curEpoch = max(existingEpochs[i], curEpoch)
				}
				curEpoch = max(curEpoch, opts.CruftMtimes[entry.ID])
				mergedAges[entry.ID] = time.Unix(int64(curEpoch), 0).UTC()
			}
			mergedMtimesBytes, encErr := pack.EncodeMtimes(decodedIdx, mergedAges, s.clock.Now())
			if encErr != nil {
				return nil, encErr
			}
			if existingMtimesErr != nil || !bytes.Equal(existingMtimesBytes, mergedMtimesBytes) {
				if err := pubTreeFile(mtimesRel, mergedMtimesBytes, false); err != nil {
					return nil, err
				}
			}
		}
		if len(opts.CruftMtimes) == 0 && packStatErr == nil && modTime.After(packInfo.ModTime) {
			if err := pubTreeFile(packPath, packBytes, false); err != nil {
				return nil, err
			}
		}
		return rescanPublished()
	} else if !isTreeMissing(idxStatErr) {
		return nil, translatePackTreeErr(idxPath, idxStatErr)
	}
	if existingPack, rErr := s.tree.ReadFile(ctx, packPath); rErr == nil {
		if !bytes.Equal(existingPack, packBytes) {
			return nil, &object.CorruptError{Location: packPath, Detail: "already-listed pack has different bytes"}
		}
	} else if !isTreeMissing(rErr) {
		return nil, translatePackTreeErr(packPath, rErr)
	} else if err := pubTreeFile(packPath, packBytes, false); err != nil {
		return nil, err
	}
	writeSidecar := func(ext string, keep bool, data []byte, writable bool) error {
		rel := stem + ext
		if !keep {
			if rmErr := s.tree.Remove(ctx, rel); rmErr != nil && !isTreeMissing(rmErr) {
				return translatePackTreeErr(rel, rmErr)
			}
			return nil
		}
		return pubTreeFile(rel, data, writable)
	}
	if err := writeSidecar(".keep", opts.Keep, formatKeepData(opts.KeepReason), true); err != nil {
		return nil, err
	}
	if err := writeSidecar(".promisor", opts.Promisor, promisorBytes, true); err != nil {
		return nil, err
	}
	if err := writeSidecar(".mtimes", len(mtimesBytes) > 0, mtimesBytes, false); err != nil {
		return nil, err
	}
	if err := writeSidecar(".rev", len(revBytes) > 0, revBytes, false); err != nil {
		return nil, err
	}
	if rmErr := s.tree.Remove(ctx, stem+".bitmap"); rmErr != nil && !isTreeMissing(rmErr) {
		return nil, translatePackTreeErr(stem+".bitmap", rmErr)
	}
	if err := pubTreeFile(idxPath, idxBytes, false); err != nil {
		return nil, err
	}
	return rescanPublished()
}

// DeleteUnlistedPack removes `.pack` and sidecar files for stem when no `.idx`
// file makes stem an active listed pack.
func (s *Store) DeleteUnlistedPack(ctx context.Context, stem string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := s.checkClosed(); err != nil {
		return err
	}
	stem = pack.TrimStem(stem)
	if s.tree != nil {
		if _, err := s.tree.Lstat(ctx, stem+".idx"); err == nil {
			return nil
		} else if !errors.Is(err, filetree.ErrNoEntry) && !errors.Is(err, os.ErrNotExist) {
			return translatePackTreeErr(stem+".idx", err)
		}
		for _, ext := range []string{".rev", ".mtimes", ".bitmap", ".promisor", ".keep", ".pack"} {
			rel := stem + ext
			if rErr := s.tree.Remove(ctx, rel); rErr != nil && !errors.Is(rErr, filetree.ErrNoEntry) && !errors.Is(rErr, os.ErrNotExist) {
				return translatePackTreeErr(rel, rErr)
			}
		}
		return nil
	}
	packPath, idxPath := filepath.Join(s.packDir, stem+".pack"), filepath.Join(s.packDir, stem+".idx")
	if _, err := os.Stat(idxPath); err == nil {
		return nil
	}
	if _, err := os.Stat(packPath); err == nil {
		unlock, lErr := s.acquireUnlistedPackLock(packPath)
		if lErr != nil {
			return lErr
		}
		defer unlock()
	}
	if _, err := os.Stat(idxPath); err == nil {
		return nil
	}
	stemPath := filepath.Join(s.packDir, stem)
	for _, ext := range []string{".rev", ".mtimes", ".bitmap", ".promisor", ".keep", ".pack"} {
		p := stemPath + ext
		if _, rErr := removePackHostFile(p); rErr != nil {
			return &object.StorageFailureError{Location: p, Cause: rErr}
		}
	}
	_ = fsio.SyncDir(s.packDir)
	return nil
}

func (s *Store) acquireUnlistedPackLock(packPath string) (func(), error) {
	s.mu.Lock()
	mu, ok := s.packLocks[packPath]
	if !ok {
		mu = &sync.Mutex{}
		s.packLocks[packPath] = mu
	}
	s.packLocksTaken++
	s.mu.Unlock()
	mu.Lock()
	f, err := fsio.OpenSharedRead(packPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return func() { mu.Unlock() }, nil
		}
		mu.Unlock()
		return nil, &object.StorageFailureError{Cause: err}
	}
	if s.lockFile != nil {
		if flockErr := s.lockFile(f); flockErr != nil {
			_ = f.Close()
			mu.Unlock()
			return nil, &object.StorageFailureError{Cause: flockErr}
		}
	}
	return func() {
		if s.unlockFile != nil {
			_ = s.unlockFile(f)
		}
		_ = f.Close()
		mu.Unlock()
	}, nil
}

func mapPackLockfileErr(targetPath string, err error) error {
	c := lockfile.Classify(err)
	switch c.Kind {
	case lockfile.KindNone:
		return nil
	case lockfile.KindCanceled:
		return c.Cause
	case lockfile.KindLockHeld:
		return &object.LockHeldError{Lock: cmp.Or(c.Path, lockfile.LockPath(targetPath))}
	case lockfile.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{Subject: cmp.Or(c.Path, targetPath), RenameCompleted: c.RenameCompleted, Cause: c.CombinedCause()}
	default:
		loc := cmp.Or(c.Path, targetPath)
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{Location: loc, Cause: c.CleanupErr, PriorCause: c.PriorErr}
		}
		return &object.StorageFailureError{Location: loc, Cause: c.CombinedCause()}
	}
}

// WritePackFileAtomically writes data to targetPath via a temporary file and
// atomic rename with shared-repository permissions perm and modification time modTime.
func WritePackFileAtomically(ctx context.Context, targetPath string, data []byte, perm fsio.SharedPerm, modTime time.Time, writable bool) error {
	baseMode := os.FileMode(0o444)
	if writable {
		baseMode = 0o644
	}
	err := lockfile.WriteAtomic(ctx, targetPath, data, lockfile.TempOptions{
		Perm:          perm,
		BaseMode:      baseMode,
		ReadOnlyFinal: !writable,
		CreateParents: true,
		ModTime:       modTime,
	})
	return mapPackLockfileErr(targetPath, err)
}
