// Package idxfile implements a DIRC and sharedindex.<hex> split-index
// [index.Store] brick (index, index.lock, and sharedindex.<hex>) over
// [filetree.Tree], along with workspace [filetree.EntryInfo] stat conversion
// helpers.
//
// Raw [Store] operations resolve and write split-index sharedindex.<hex> base
// files when link extensions or [Options.SplitIndex] are active while
// preserving unexpanded 040000 sdir sparse-directory entries without requiring
// an [object.Reader]. Callers requiring automatic sdir tree expansion compose
// [index.WrapSparse] over [Store], and callers inspecting a single unmerged
// DIRC payload directly use [dirc.DecodeSplit].
package idxfile

import (
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
)

const (
	// DefaultMaxSplitPercent is the default split-index rollover threshold
	// (20%) before publishing a fresh `sharedindex.<hex>`.
	DefaultMaxSplitPercent = 20

	defaultIndexFileName = "index"
	sharedIndexPrefix    = "sharedindex."
)

// Options configures a `DIRC` and split-index file [Store] opened via [Open] or
// [OpenTree].
type Options struct {
	// FileName is the single-segment relative file name inside the store's
	// directory or confined tree (defaults to "index" when empty).
	FileName string
	// SharedTree is an optional confined tree for `sharedindex.<hex>` files.
	// Defaults to the store's primary tree when unset.
	SharedTree     filetree.Tree
	Version        uint32
	SkipHash       bool
	WriteCacheTree bool
	// SplitIndex enables writing split-index `link` deltas and `sharedindex.<hex>`
	// base files.
	SplitIndex bool
	// MaxSplitPercent (0..100) bounds local delta entries as a percentage of total
	// entries before rolling a fresh `sharedindex.<hex>`. 0 always writes a new
	// shared index; 100 never rolls over while a valid base shared index exists.
	MaxSplitPercent   int
	StatOptions       index.StatOptions
	WaitBound         time.Duration
	Perm              fsio.SharedPerm
	CreateParents     bool
	CompanionPID      int
	Validator         index.EntryValidator
	ExtensionDecoders map[dirc.ExtensionSignature]dirc.ExtensionDecoder

	afterLockAcquire   func()
	beforeCommit       func()
	syncDir            func(dir string) error
	onReadRetry        func(attempt int)
	afterSharedPublish func(sharedName string)
}

// DefaultOptions returns standard `DIRC` file store options with
// `FileName: "index"`, `WriteCacheTree: true`,
// `MaxSplitPercent: DefaultMaxSplitPercent`, and [index.DefaultStatOptions].
func DefaultOptions() Options {
	return Options{
		FileName:        defaultIndexFileName,
		WriteCacheTree:  true,
		MaxSplitPercent: DefaultMaxSplitPercent,
		StatOptions:     index.DefaultStatOptions(),
	}
}

// Validate checks that o holds valid option values.
func (o Options) Validate() error {
	if o.Version != 0 && (o.Version < 2 || o.Version > 4) {
		return &index.InvalidOptionError{
			Field:  "Version",
			Reason: fmt.Sprintf("unsupported index version %d (must be 0, 2, 3, or 4)", o.Version),
		}
	}
	if o.WaitBound < 0 {
		return &index.InvalidOptionError{
			Field:  "WaitBound",
			Reason: fmt.Sprintf("negative wait bound %v", o.WaitBound),
		}
	}
	if o.MaxSplitPercent < 0 || o.MaxSplitPercent > 100 {
		return &index.InvalidOptionError{
			Field:  "MaxSplitPercent",
			Reason: fmt.Sprintf("max split percent %d out of range 0..100", o.MaxSplitPercent),
		}
	}
	if o.StatOptions.CheckStat != 0 {
		if err := index.ValidateStatOptions(o.StatOptions); err != nil {
			return err
		}
	}
	if o.FileName != "" {
		if err := validateSingleSegmentFileName(o.FileName, "FileName"); err != nil {
			return err
		}
	}
	return nil
}

func validateSingleSegmentFileName(name, field string) error {
	if name == "." || name == ".." {
		return &index.InvalidOptionError{
			Field:  field,
			Reason: fmt.Sprintf("invalid index file name %q", name),
		}
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return &index.InvalidOptionError{
			Field:  field,
			Reason: fmt.Sprintf("index file name %q must not contain path separators or NUL", name),
		}
	}
	if strings.HasSuffix(name, ".lock") {
		return &index.InvalidOptionError{
			Field:  field,
			Reason: fmt.Sprintf("index file name %q must not end with .lock", name),
		}
	}
	return nil
}
