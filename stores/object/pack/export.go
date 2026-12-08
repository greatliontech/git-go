package objpack

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
)

// ExportOptions configures standalone packfile export via ExportPacks.
type ExportOptions struct {
	DestPrefix, KeepNote                           string
	IDs                                            []object.ID
	Format                                         object.Format
	Clock                                          object.Clock
	ModTime                                        time.Time
	WriteOptions                                   pack.WriteOptions
	IndexVersion                                   uint32
	WriteReverseIndex, WriteMtimes, Keep, Promisor bool
	Ages                                           map[object.ID]time.Time
	PromisorRefs                                   []promisor.Ref
	FileMode, SidecarMode, DirMode                 os.FileMode
}

// DefaultExportOptions returns sensible explicit defaults for ExportOptions
// (pack v2 writer defaults, version-2 index encoding, and standard directory,
// packfile, and sidecar permissions).
func DefaultExportOptions() ExportOptions {
	return ExportOptions{
		WriteOptions: pack.DefaultWriteOptions(),
		IndexVersion: 2,
		DirMode:      0o755,
		FileMode:     0o444,
		SidecarMode:  0o644,
	}
}

// ExportedPackRecord describes one exported packfile and its published sidecars.
type ExportedPackRecord struct {
	Checksum                                                             object.ID
	PackPath, IndexPath, ReversePath, MtimesPath, KeepPath, PromisorPath string
	IDs                                                                  []object.ID
}

// ExportResult reports the completed and uncertain pack exports from ExportPacks.
type ExportResult struct {
	Packs, Uncertain []ExportedPackRecord
	PackPaths        []string
}

// ExportPacksError wraps a mid-export failure along with any already-completed
// or outcome-uncertain pack records.
type ExportPacksError struct {
	Completed, Uncertain []ExportedPackRecord
	Err                  error
}

// Error formats the partial pack export failure diagnostic.
func (e *ExportPacksError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("pack export failed after %d completed pack(s): %v", len(e.Completed), e.Err)
}

// Unwrap returns the underlying export error.
func (e *ExportPacksError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ExportPacks writes requested objects from src to one or more indexed packfiles
// under opts.DestPrefix.
func ExportPacks(ctx context.Context, src object.Reader, opts ExportOptions) (ExportResult, error) {
	if ctx == nil {
		panic("objpack: nil context.Context in ExportPacks is misuse")
	}
	if src == nil {
		panic("objpack: nil Source Reader in ExportPacks is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return ExportResult{}, err
	}
	if strings.TrimSpace(opts.DestPrefix) == "" {
		return ExportResult{}, &pack.InvalidOptionsError{Field: "DestPrefix", Value: opts.DestPrefix, Reason: "export destination prefix must be non-empty"}
	}
	format := opts.Format
	if !format.Valid() {
		if f, ok := object.UnwrapAs[object.Formatter](src); ok {
			format = f.Format()
		} else if len(opts.IDs) > 0 && opts.IDs[0].IsSet() {
			format = opts.IDs[0].Format()
		}
	}
	if !format.Valid() {
		return ExportResult{}, &object.InvalidIDError{Format: format}
	}
	if opts.IndexVersion != 0 && opts.IndexVersion != 1 && opts.IndexVersion != 2 {
		return ExportResult{}, &pack.InvalidOptionsError{Field: "IndexVersion", Value: strconv.FormatUint(uint64(opts.IndexVersion), 10), Reason: "index version must be 1 or 2"}
	}
	writeSrc := src
	if _, ok := object.UnwrapAs[object.Formatter](src); !ok {
		writeSrc = exportFormattedReader{Reader: src, format: format}
	}
	writeOpts := opts.WriteOptions
	writeOpts.AllowThin, writeOpts.ReceiverHasIDs = false, nil
	if _, vErr := pack.ValidateWriteOptions(ctx, writeSrc, opts.IDs, writeOpts); vErr != nil {
		return ExportResult{}, vErr
	}
	dedupIDs := object.NormalizeIDSet(opts.IDs)
	if len(dedupIDs) == 0 {
		return ExportResult{}, nil
	}
	destDir, basePrefix := filepath.Dir(opts.DestPrefix), filepath.Base(opts.DestPrefix)
	if !strings.HasSuffix(basePrefix, "-") {
		basePrefix += "-"
	}
	dirMode, fileMode, sidecarMode := cmp.Or(opts.DirMode, os.FileMode(0o755)), cmp.Or(opts.FileMode, os.FileMode(0o444)), cmp.Or(opts.SidecarMode, os.FileMode(0o644))
	if err := os.MkdirAll(destDir, dirMode); err != nil {
		return ExportResult{}, &object.StorageFailureError{Cause: err}
	}
	modTime := opts.ModTime
	if modTime.IsZero() {
		modTime = cmp.Or(opts.Clock, object.SystemClock()).Now()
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
		tmp, tErr := lockfile.CreateTemp(ctx, destDir, "export", lockfile.TempOptions{
			BaseMode:      fileMode,
			ReadOnlyFinal: fileMode&0o222 == 0,
			ModTime:       modTime,
		})
		if tErr != nil {
			return nil, mapPackLockfileErr(destDir, tErr)
		}
		stagedPacks = append(stagedPacks, tmp)
		return noCloseTempSink{TempFile: tmp}, nil
	}, writeSrc, dedupIDs, writeOpts)
	if err != nil {
		return ExportResult{}, err
	}
	var completed, uncertain []ExportedPackRecord
	var packPaths []string
	fail := func(err error) (ExportResult, error) {
		return ExportResult{Packs: completed, PackPaths: packPaths, Uncertain: uncertain}, &ExportPacksError{Completed: completed, Uncertain: uncertain, Err: err}
	}
	writeFile := func(path string, data []byte, mode os.FileMode) error {
		return mapPackLockfileErr(path, lockfile.WriteAtomic(ctx, path, data, lockfile.TempOptions{BaseMode: mode, ModTime: modTime}))
	}
	for idx, sp := range streamRes {
		if err := checkContext(ctx); err != nil {
			return fail(err)
		}
		checksum := sp.PackChecksum
		stem := filepath.Join(destDir, basePrefix+checksum.String())
		rec := ExportedPackRecord{Checksum: checksum, PackPath: stem + ".pack", IndexPath: stem + ".idx", IDs: make([]object.ID, len(sp.Entries))}
		indexEntries := make([]pack.IndexEntry, len(sp.Entries))
		for i, we := range sp.Entries {
			rec.IDs[i] = we.ID
			indexEntries[i] = pack.IndexEntry{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true}
		}
		object.SortIDs(rec.IDs)
		var idxBytes []byte
		if opts.IndexVersion == 1 {
			idxBytes, err = pack.EncodeIndexV1(format, indexEntries, checksum)
		} else {
			idxBytes, err = pack.EncodeIndexV2(format, indexEntries, checksum)
		}
		if err != nil {
			return fail(err)
		}
		decodedIdx, decErr := pack.DecodeIndex(format, idxBytes)
		if decErr != nil {
			return fail(decErr)
		}
		stagedPacks[idx].SetInitialModTime(modTime)
		if err := mapPackLockfileErr(rec.PackPath, stagedPacks[idx].Publish(ctx, rec.PackPath)); err != nil {
			return fail(err)
		}
		if opts.Keep {
			rec.KeepPath = stem + ".keep"
			var keepContent []byte
			if opts.KeepNote != "" {
				keepContent = []byte(strings.TrimSuffix(opts.KeepNote, "\n") + "\n")
			}
			if err := writeFile(rec.KeepPath, keepContent, sidecarMode); err != nil {
				return fail(err)
			}
		}
		if opts.Promisor {
			rec.PromisorPath = stem + ".promisor"
			promBytes, pErr := promisor.FormatFile(format, opts.PromisorRefs)
			if pErr != nil {
				return fail(pErr)
			}
			if err := writeFile(rec.PromisorPath, promBytes, sidecarMode); err != nil {
				return fail(err)
			}
		}
		if opts.WriteReverseIndex {
			rec.ReversePath = stem + ".rev"
			revBytes, rErr := pack.EncodeReverseIndex(decodedIdx)
			if rErr != nil {
				return fail(rErr)
			}
			if err := writeFile(rec.ReversePath, revBytes, fileMode); err != nil {
				return fail(err)
			}
		}
		if opts.WriteMtimes {
			rec.MtimesPath = stem + ".mtimes"
			mtimesBytes, mErr := pack.EncodeMtimes(decodedIdx, opts.Ages, modTime)
			if mErr != nil {
				return fail(mErr)
			}
			if err := writeFile(rec.MtimesPath, mtimesBytes, fileMode); err != nil {
				return fail(err)
			}
		}
		if err := writeFile(rec.IndexPath, idxBytes, fileMode); err != nil {
			if errors.Is(err, object.ErrOutcomeUnknown) {
				uncertain = append(uncertain, rec)
			}
			return fail(err)
		}
		completed, packPaths = append(completed, rec), append(packPaths, rec.PackPath)
	}
	return ExportResult{Packs: completed, PackPaths: packPaths, Uncertain: uncertain}, nil
}

type exportFormattedReader struct {
	object.Reader
	format object.Format
}

func (r exportFormattedReader) Format() object.Format { return r.format }

// ExportPacks writes standalone packfiles under spec.DestPrefix, satisfying
// [repack.PackExporter].
func (s *Store) ExportPacks(ctx context.Context, src object.Reader, spec repack.PackExportSpec) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := s.checkClosed(); err != nil {
		return nil, err
	}
	opts := DefaultExportOptions()
	opts.IDs = spec.IDs
	opts.DestPrefix = spec.DestPrefix
	opts.Format = s.format
	opts.Clock = s.clock
	opts.WriteMtimes = true
	opts.Ages = spec.Ages
	opts.WriteOptions = spec.WriteOptions
	expRes, err := ExportPacks(ctx, src, opts)
	return expRes.PackPaths, err
}
