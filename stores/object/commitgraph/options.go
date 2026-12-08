// Package objcommitgraph implements a directory commit-graph version 1 store
// brick over [filetree.Tree],
// providing local and ordered-alternates graph discovery, retired-layer
// rediscovery, serialized single-file and split-chain publication, single-to-split
// conversion with base rechecking, ordered layer and layout expiry, and
// structural and object-correspondence verification.
package objcommitgraph

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

const (
	// SingleGraphPath is the object-directory-relative path of a standalone commit-graph file.
	SingleGraphPath = "info/commit-graph"
	// SingleGraphLockPath is the object-directory-relative lockfile path for SingleGraphPath.
	SingleGraphLockPath = "info/commit-graph.lock"
	// SplitGraphsDir is the object-directory-relative directory holding split commit-graph files.
	SplitGraphsDir = "info/commit-graphs"
	// ChainFilePath is the object-directory-relative path of a split commit-graph chain file.
	ChainFilePath = "info/commit-graphs/commit-graph-chain"
	// ChainFileLockPath is the object-directory-relative lockfile path for ChainFilePath.
	ChainFileLockPath = "info/commit-graphs/commit-graph-chain.lock"
)

// LayerFilePath returns the object-directory-relative path
// ("info/commit-graphs/graph-<checksum>.graph") for a split commit-graph layer.
func LayerFilePath(checksum object.ID) string {
	return SplitGraphsDir + "/graph-" + checksum.String() + ".graph"
}

// Options configures a directory commit-graph [Store] opened by [Open] or [OpenTree].
type Options struct {
	Trust                 commitgraph.TrustMode
	Damage                commitgraph.DamagePolicy
	BloomVersion          commitgraph.BloomHashVersion
	DisableBloom          bool
	DisableGenerations    bool
	DisableCorrectedDate  bool
	Perm                  fsio.SharedPerm
	CreateParents         bool
	CompanionPID          int
	Clock                 object.Clock
	DeferInitialDiscovery bool

	afterSingleUnlink func()
	afterExpireUnlink func(path string)
	beforeChainCommit func()
	syncDir           func(relDir string) error
}

// DefaultOptions returns [Options] configured for checksum-trusted
// acceleration ([commitgraph.TrustNativeChecksum]), authoritative fallback on
// damaged files ([commitgraph.DamageFallback]), and inherited Bloom hash version.
func DefaultOptions() Options {
	return Options{
		Trust:        commitgraph.TrustNativeChecksum,
		Damage:       commitgraph.DamageFallback,
		BloomVersion: commitgraph.BloomVersionInherit,
	}
}

// Validate checks that o holds valid option enum values.
func (o Options) Validate() error {
	return commitgraph.ValidateReaderOptions(o.readerOptions(object.FormatUnset, nil))
}

func (o Options) readerOptions(format object.Format, shallowSrc shallow.Source) commitgraph.ReaderOptions {
	return commitgraph.ReaderOptions{
		Format:               format,
		Shallow:              shallowSrc,
		Trust:                o.Trust,
		Damage:               o.Damage,
		DisableGenerations:   o.DisableGenerations,
		DisableCorrectedDate: o.DisableCorrectedDate,
		DisableBloom:         o.DisableBloom,
		BloomVersion:         o.BloomVersion,
	}
}

// WriteOptions configures commit-graph generation and publication in [Store.Write].
type WriteOptions struct {
	Selection             commitgraph.SelectionMode
	Commits               []object.ID
	PackIndexes           []string
	Append                bool
	OrderByInput          bool
	Split                 commitgraph.SplitMode
	SizeMultiple          int
	MaxCommits            int
	ChangedPaths          commitgraph.ChangedPathsMode
	BloomHashVersion      commitgraph.BloomHashVersion
	BloomNumHashes        uint32
	BloomBitsPerEntry     uint32
	MaxNewFilters         int
	DisableGenerationData bool
	// IgnoreExisting rebuilds exclusively from authoritative kept objects without
	// consulting or inheriting any existing on-disk commit-graph.
	IgnoreExisting bool
}

// DefaultWriteOptions returns [WriteOptions] with standard defaults:
// [commitgraph.SelectAllHeld], [commitgraph.SplitNone], SizeMultiple 2,
// MaxCommits 0, [commitgraph.ChangedPathsInherit],
// [commitgraph.BloomVersionInherit], and unlimited MaxNewFilters (-1).
func DefaultWriteOptions() WriteOptions {
	return WriteOptions{
		Selection:        commitgraph.SelectAllHeld,
		Split:            commitgraph.SplitNone,
		SizeMultiple:     2,
		MaxCommits:       0,
		ChangedPaths:     commitgraph.ChangedPathsInherit,
		BloomHashVersion: commitgraph.BloomVersionInherit,
		MaxNewFilters:    -1,
	}
}

// UpdateSummary records the object-directory-relative file paths written or
// rewritten, touched (mtime refreshed), superseded and left for explicit expiry,
// and removed by a [Store.Write] operation.
type UpdateSummary struct {
	Written       []string
	Touched       []string
	LeftForExpiry []string
	Removed       []string
}

// WriteResult reports the outcome of a [Store.Write] operation.
type WriteResult struct {
	NoOp           bool
	ShallowNoOp    bool
	EmptyNoOp      bool
	File           *commitgraph.File
	Chain          *commitgraph.Chain
	CoveredCommits []object.ID
	Summary        UpdateSummary
}

// CommitGraphWriter is a narrow single-method capability implemented by
// commit-graph stores and directory object stores that build and durably
// publish commit-graph updates.
type CommitGraphWriter interface {
	WriteCommitGraph(ctx context.Context, opts WriteOptions) (WriteResult, error)
}

// Validate checks that o holds valid pack-index segment names, option enum
// discriminators, numeric bounds, and selection combinations.
func (o WriteOptions) Validate() error {
	for _, idxName := range o.PackIndexes {
		if err := validatePackIndexTreePath(idxName); err != nil {
			return err
		}
	}
	_, err := o.resolveSelection()
	return err
}

// PreflightWrite validates opts, format, supplied commit IDs, and ctx in exact
// precedence order before any storage read or lock acquisition: pack-index tree
// path -> write options -> hash format & wrong-format ID -> unset/null ID ->
// already-raised context cancellation.
func PreflightWrite(ctx context.Context, format object.Format, opts WriteOptions) error {
	if ctx == nil {
		panic("objcommitgraph: nil context.Context is misuse")
	}
	if err := opts.Validate(); err != nil {
		return err
	}
	if err := validateSuppliedIDs(format, opts.Commits); err != nil {
		return err
	}
	return ctx.Err()
}

// ExpireOptions configures explicit commit-graph expiry in [Store.Expire].
type ExpireOptions struct {
	// ExpireBefore removes unreferenced local .graph layer files whose
	// modification time is at most ExpireBefore. When zero, the store's clock
	// (defaulting to current wall-clock time) is used.
	ExpireBefore time.Time
}

// DefaultExpireOptions returns [ExpireOptions] with a zero cutoff (selecting
// current wall-clock time at execution).
func DefaultExpireOptions() ExpireOptions {
	return ExpireOptions{}
}

// ExpireSummary reports the object-directory-relative file paths removed (and,
// on mid-expiry cancellation or uncertain durability, any uncertain and
// unapplied paths) by [Store.Expire].
type ExpireSummary struct {
	Removed   []string
	Uncertain string
	Unapplied []string
}

func validateHostDirPath(p string) error {
	if p == "" || strings.ContainsRune(p, '\x00') {
		return &filetree.StorageFailureError{
			Path: p,
			Op:   "open-root",
			Err:  os.ErrInvalid,
		}
	}
	return nil
}

func validatePackIndexTreePath(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return &filetree.OutsideRootError{
			Path:   "pack/" + name,
			Reason: "pack index name must be a single path segment",
		}
	}
	return nil
}

func (o WriteOptions) resolveSelection() (commitgraph.SelectionMode, error) {
	if !o.Selection.Valid() {
		return 0, &commitgraph.InvalidOptionsError{
			Option: "Selection",
			Value:  fmt.Sprintf("%d", o.Selection),
			Reason: "unknown commit selection mode",
		}
	}
	if !o.Split.Valid() {
		return 0, &commitgraph.InvalidOptionsError{
			Option: "Split",
			Value:  fmt.Sprintf("%d", o.Split),
			Reason: "unknown split mode",
		}
	}
	if o.SizeMultiple < 0 {
		return 0, &commitgraph.InvalidOptionsError{
			Option: "SizeMultiple",
			Value:  fmt.Sprintf("%d", o.SizeMultiple),
			Reason: "size multiple must be non-negative",
		}
	}
	if o.MaxCommits < 0 {
		return 0, &commitgraph.InvalidOptionsError{
			Option: "MaxCommits",
			Value:  fmt.Sprintf("%d", o.MaxCommits),
			Reason: "max commits must be non-negative",
		}
	}
	if !o.ChangedPaths.Valid() {
		return 0, &commitgraph.InvalidOptionsError{
			Option: "ChangedPaths",
			Value:  fmt.Sprintf("%d", o.ChangedPaths),
			Reason: "unknown changed-paths mode",
		}
	}
	if !o.BloomHashVersion.Valid() {
		return 0, &commitgraph.InvalidOptionsError{
			Option: "BloomHashVersion",
			Value:  fmt.Sprintf("%d", o.BloomHashVersion),
			Reason: "Bloom hash version must be inherit (0), 1, or 2",
		}
	}

	if len(o.PackIndexes) > 0 {
		for _, idxName := range o.PackIndexes {
			if !strings.HasSuffix(idxName, ".idx") || len(idxName) <= len(".idx") {
				return 0, &commitgraph.InvalidOptionsError{
					Option: "PackIndexes",
					Value:  idxName,
					Reason: "pack index name must end in .idx",
				}
			}
		}
		if len(o.Commits) > 0 || (o.Selection != commitgraph.SelectPackCommits && o.Selection != commitgraph.SelectAllHeld) {
			return 0, &commitgraph.InvalidOptionsError{
				Option: "PackIndexes",
				Reason: "pack index selection cannot be combined with explicit commit selection",
			}
		}
		return commitgraph.SelectPackCommits, nil
	}
	if o.Selection == commitgraph.SelectPackCommits && len(o.Commits) > 0 {
		return 0, &commitgraph.InvalidOptionsError{
			Option: "Commits",
			Reason: "SelectPackCommits uses PackIndexes rather than explicit Commits",
		}
	}
	if o.Selection == commitgraph.SelectAllHeld && len(o.Commits) > 0 {
		return 0, &commitgraph.InvalidOptionsError{
			Option: "Commits",
			Reason: "explicit commit IDs require SelectCommits or SelectReachable",
		}
	}
	return o.Selection, nil
}

func validateBaseFormat(format object.Format, base object.Reader) error {
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if base != nil {
		if f, ok := object.UnwrapAs[object.Formatter](base); ok {
			baseFmt := f.Format()
			if baseFmt != object.FormatUnset && !baseFmt.Valid() {
				return &object.InvalidIDError{Format: baseFmt}
			}
			if baseFmt.Valid() && baseFmt != format {
				return &object.FormatMismatchError{
					Expected: format,
					Actual:   baseFmt,
				}
			}
		}
	}
	return nil
}

func validateSuppliedIDs(format object.Format, groups ...[]object.ID) error {
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	for _, ids := range groups {
		for _, id := range ids {
			if id.IsSet() && id.Format() != format {
				return &object.FormatMismatchError{
					Expected: format,
					Actual:   id.Format(),
					ID:       id,
				}
			}
		}
	}
	for _, ids := range groups {
		for _, id := range ids {
			if !id.IsSet() || id.IsNull() {
				return &object.InvalidLookupArgumentError{ID: id}
			}
		}
	}
	return nil
}
