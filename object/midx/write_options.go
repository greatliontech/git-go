package midx

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/greatliontech/git-go/object"
)

// CandidateWriteOptions configures single-layer, incremental-chain, or
// chain-compaction multi-pack-index publication over pack candidates.
type CandidateWriteOptions struct {
	Incremental, WriteReverseIndex, WriteBitmap, Compact, Geometric bool
	PackSubset                                                      []string
	PreferredPack                                                   string
	BitmapWriter                                                    func(ctx context.Context, midx *Decoded, revOrder []uint32) ([]byte, error)
	CompactFrom, CompactTo, GeometricSplitFactor, NewLayerThreshold int
	RewrittenTipEntryCount                                          int
	MaintWaitBound, LockWaitBound                                   time.Duration
	SuppliedMIDXLock                                                io.Closer
}

// CandidateWriteResult summarizes the outcome of writing or compacting a
// multi-pack-index over pack candidates.
type CandidateWriteResult struct {
	Path, PreferredPack                                  string
	Checksum                                             object.ID
	ChainChecksums                                       []object.ID
	PackNames, WrittenPaths, RemovedPaths, RetainedPaths []string
	ObjectCount                                          int
	Unchanged                                            bool
}

// DefaultCandidateWriteOptions returns the standard geometric and layer-threshold
// preset for [CandidateWriteOptions].
func DefaultCandidateWriteOptions() CandidateWriteOptions {
	return CandidateWriteOptions{
		GeometricSplitFactor: 2,
		NewLayerThreshold:    8,
	}
}

// ValidateCandidateWriteOptions validates opts and resolves effective geometric
// split factor and new-layer threshold defaults.
func ValidateCandidateWriteOptions(opts CandidateWriteOptions, subject string) (int, int, error) {
	splitFactor, threshold := cmp.Or(opts.GeometricSplitFactor, 2), cmp.Or(opts.NewLayerThreshold, 8)
	switch {
	case opts.MaintWaitBound < 0:
		return 0, 0, &InvalidOptionsError{
			Field:  "MaintWaitBound",
			Value:  opts.MaintWaitBound.String(),
			Reason: "maintenance lock wait bound must not be negative",
		}
	case opts.LockWaitBound < 0:
		return 0, 0, &InvalidOptionsError{
			Field:  "LockWaitBound",
			Value:  opts.LockWaitBound.String(),
			Reason: "MIDX lock wait bound must not be negative",
		}
	case splitFactor < 2:
		return 0, 0, &InvalidOptionsError{
			Field:  "GeometricSplitFactor",
			Value:  strconv.Itoa(opts.GeometricSplitFactor),
			Reason: "geometric split factor must be at least 2",
		}
	case threshold < 1:
		return 0, 0, &InvalidOptionsError{
			Field:  "NewLayerThreshold",
			Value:  strconv.Itoa(opts.NewLayerThreshold),
			Reason: "new-layer threshold must be at least 1",
		}
	case opts.Compact && (opts.CompactFrom < 0 || opts.CompactTo < opts.CompactFrom):
		return 0, 0, &InvalidOptionsError{
			Field:  "CompactRange",
			Value:  fmt.Sprintf("%d..%d", opts.CompactFrom, opts.CompactTo),
			Reason: "invalid compaction layer range",
		}
	case opts.WriteBitmap && opts.BitmapWriter == nil:
		return 0, 0, &object.CapabilityUnavailableError{
			Capability: "BitmapGenerator",
			Subject:    cmp.Or(subject, "object/midx"),
		}
	}
	return splitFactor, threshold, nil
}
