package objpack

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

// StandaloneIndexOptions configures standalone pack indexing via IndexPack.
type StandaloneIndexOptions struct {
	PackPath, IndexPath string
	Format              object.Format
	WriteReverseIndex   bool
	Policy              object.Validator
}

// DefaultStandaloneIndexOptions returns standard [StandaloneIndexOptions].
func DefaultStandaloneIndexOptions() StandaloneIndexOptions {
	return StandaloneIndexOptions{}
}

// IndexPack reads an existing packfile from opts.PackPath and atomically writes
// its .idx (and optional .rev) sidecar without requiring a Store instance.
func IndexPack(ctx context.Context, opts StandaloneIndexOptions) (object.ID, error) {
	if ctx == nil {
		panic("objpack: nil context.Context in IndexPack is misuse")
	}
	if !opts.Format.Valid() {
		return object.ID{}, &object.InvalidIDError{Format: opts.Format}
	}
	idxPath := opts.IndexPath
	if idxPath == "" {
		if !strings.HasSuffix(opts.PackPath, ".pack") {
			return object.ID{}, &pack.InvalidOptionsError{Field: "PackPath", Value: opts.PackPath, Reason: "pack path must end with .pack when IndexPath is omitted"}
		}
		idxPath = strings.TrimSuffix(opts.PackPath, ".pack") + ".idx"
	}
	if err := checkContext(ctx); err != nil {
		return object.ID{}, err
	}
	packFile, err := fsio.OpenSharedRead(opts.PackPath)
	if err != nil {
		return object.ID{}, &object.StorageFailureError{Cause: err}
	}
	defer func() { _ = packFile.Close() }()
	res, err := pack.Ingest(ctx, opts.Format, packFile, pack.IngestOptions{AllowThin: true, Policy: opts.Policy, RecordEntries: true})
	if err != nil {
		return object.ID{}, err
	}
	idxEntries := make([]pack.IndexEntry, len(res.Entries))
	for i, e := range res.Entries {
		idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	idxBytes, err := pack.EncodeIndexV2(opts.Format, idxEntries, res.PackChecksum)
	if err := cmp.Or(err, checkContext(ctx)); err != nil {
		return object.ID{}, err
	}
	var revPath string
	if opts.WriteReverseIndex {
		revPath = strings.TrimSuffix(idxPath, ".idx") + ".rev"
		decodedIdx, dErr := pack.DecodeIndex(opts.Format, idxBytes)
		if dErr != nil {
			return object.ID{}, dErr
		}
		revBytes, rErr := pack.EncodeReverseIndex(decodedIdx)
		if rErr != nil {
			return object.ID{}, rErr
		}
		if err := mapPackLockfileErr(revPath, lockfile.WriteAtomic(ctx, revPath, revBytes, lockfile.TempOptions{BaseMode: 0o444})); err != nil {
			return object.ID{}, err
		}
	}
	if err := mapPackLockfileErr(idxPath, lockfile.WriteAtomic(ctx, idxPath, idxBytes, lockfile.TempOptions{BaseMode: 0o444})); err != nil {
		if opts.WriteReverseIndex && !errors.Is(err, object.ErrOutcomeUnknown) {
			_, _ = removePackHostFile(revPath)
		}
		return object.ID{}, err
	}
	return res.PackChecksum, nil
}
