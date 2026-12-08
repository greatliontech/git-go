// Package reftable implements Git's binary reftable (.ref) v1 and v2 table
// codecs, tables.list and filename codecs, N-way merged stack reader, geometric
// auto-compaction selector, physical stack inspection contracts, and generic
// [StackHost] stack store engine.
//
// Stack mutation, geometric auto-compaction, reflog history transfer, and
// expiry run over the narrow [StackHost] interface rather than inside a
// filesystem-bound store package. Expressing the tables.list.lock and
// per-table .lock protocol abstractly lets POSIX .git/reftable stores and
// non-POSIX or cloud CAS backends share one stack state machine, with non-POSIX
// hosts implementing directory-sync and table-lock hooks as lightweight leases
// or no-ops.
package reftable

import (
	"strconv"

	"github.com/greatliontech/git-go/object"
)

// Reftable wire format versions and option bounds.
const (
	FormatVersionSHA1   = 1
	FormatVersionSHA256 = 2

	DefaultBlockSize        = 4096
	MaxBlockSize            = 16_777_215
	DefaultRestartInterval  = 16
	MaxRestartInterval      = 65_535
	DefaultCompactionFactor = 2
	MaxCompactionFactor     = 255
	MaxHistoryRecordBytes   = 16_770_000

	HeaderSizeV1 = 24
	HeaderSizeV2 = 28
	FooterSizeV1 = 68
	FooterSizeV2 = 72
)

// HeaderSizeForFormat returns the canonical written header byte length for format.
func HeaderSizeForFormat(format object.Format) int {
	if format == object.SHA256 {
		return HeaderSizeV2
	}
	return HeaderSizeV1
}

// FooterSizeForVersion returns the footer byte length for table version 1 or 2.
func FooterSizeForVersion(version uint8) (int, bool) {
	switch version {
	case FormatVersionSHA1:
		return FooterSizeV1, true
	case FormatVersionSHA256:
		return FooterSizeV2, true
	default:
		return 0, false
	}
}

// WriterOptions configures pure reftable table encoding.
//
// The zero value uses [DefaultBlockSize] (unless Unaligned is true),
// [DefaultRestartInterval], and WriteObjectIndex == false; use
// [DefaultWriterOptions] to enable 'o' object-index block emission.
type WriterOptions struct {
	// BlockSize is the padded block size in bytes (0 selects DefaultBlockSize = 4096
	// unless Unaligned is true). Must lie in [0, 16777215].
	BlockSize int
	// Unaligned writes an unaligned table (header block size 0).
	// Requires BlockSize == 0.
	Unaligned bool
	// RestartInterval is the number of records per block restart point (0 selects
	// DefaultRestartInterval = 16). Must lie in [0, 65535].
	RestartInterval int
	// WriteObjectIndex writes 'o' object-index blocks when true and non-null
	// object IDs are present; when false, the 'o' section is omitted.
	WriteObjectIndex bool
}

// DefaultWriterOptions returns Git's standard reftable writer options with
// [DefaultBlockSize], [DefaultRestartInterval], and object-index blocks
// enabled.
func DefaultWriterOptions() WriterOptions {
	return WriterOptions{
		BlockSize:        DefaultBlockSize,
		RestartInterval:  DefaultRestartInterval,
		WriteObjectIndex: true,
	}
}

// ResolvedWriterOptions holds validated, defaulted writer parameters.
type ResolvedWriterOptions struct {
	BlockSize        int
	RestartInterval  int
	WriteObjectIndex bool
}

// ResolveWriterOptions validates and defaults opts.
func ResolveWriterOptions(opts WriterOptions) (ResolvedWriterOptions, error) {
	if opts.BlockSize < 0 || opts.BlockSize > MaxBlockSize {
		return ResolvedWriterOptions{}, &InvalidOptionsError{
			Option: "BlockSize",
			Value:  strconv.Itoa(opts.BlockSize),
			Reason: "block size must be in [0, 16777215]",
		}
	}
	if opts.Unaligned && opts.BlockSize != 0 {
		return ResolvedWriterOptions{}, &InvalidOptionsError{
			Option: "BlockSize",
			Value:  strconv.Itoa(opts.BlockSize),
			Reason: "unaligned mode requires BlockSize == 0",
		}
	}
	if opts.RestartInterval < 0 || opts.RestartInterval > MaxRestartInterval {
		return ResolvedWriterOptions{}, &InvalidOptionsError{
			Option: "RestartInterval",
			Value:  strconv.Itoa(opts.RestartInterval),
			Reason: "restart interval must be in [0, 65535]",
		}
	}
	bs := opts.BlockSize
	if bs == 0 && !opts.Unaligned {
		bs = DefaultBlockSize
	}
	ri := opts.RestartInterval
	if ri == 0 {
		ri = DefaultRestartInterval
	}
	return ResolvedWriterOptions{
		BlockSize:        bs,
		RestartInterval:  ri,
		WriteObjectIndex: opts.WriteObjectIndex,
	}, nil
}

// ValidateCompactionFactor resolves a geometric compaction factor in [0, 255]
// (defaulting 0 to DefaultCompactionFactor = 2) or returns *InvalidCompactionFactorError.
func ValidateCompactionFactor(factor int) (int, error) {
	if factor < 0 || factor > MaxCompactionFactor {
		return 0, &InvalidCompactionFactorError{Factor: factor}
	}
	if factor == 0 {
		return DefaultCompactionFactor, nil
	}
	return factor, nil
}

// ValidateCompactionOption validates a store-level geometric compaction factor
// option in [0, 255], returning *InvalidOptionsError when out of range.
func ValidateCompactionOption(factor int) (int, error) {
	resolved, err := ValidateCompactionFactor(factor)
	if err != nil {
		return 0, &InvalidOptionsError{
			Option: "CompactionFactor",
			Value:  strconv.Itoa(factor),
			Reason: "geometric compaction factor must be in [0, 255]",
		}
	}
	return resolved, nil
}
