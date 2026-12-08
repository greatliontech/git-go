package reffiles

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
)

// PartitionOptions configures [OpenPartition] for a files-layout reference view
// over a shared directory and an optional private overlay directory.
// Zero-value fields carry no implicit .git layout defaults: [Options.IgnorePath]
// and PrivateNames are nil unless explicitly supplied by the caller.
type PartitionOptions struct {
	// PrivateDir is the optional private reference directory. Empty opens an
	// unpartitioned single-directory shared view.
	PrivateDir string
	// SharedDir is the shared reference directory (required).
	SharedDir string
	// Format is the repository's object hash format (SHA1 or SHA256).
	Format object.Format
	// Files configures the underlying files store brick(s).
	Files Options
	// PrivateAccessBoundary optionally overrides Files.AccessBoundary when
	// opening PrivateDir.
	PrivateAccessBoundary string
	// PrivateNames classifies reference names routed to PrivateDir (returning
	// true for private names). Required when PrivateDir is non-empty.
	PrivateNames func(reference.Name) bool
	// QualifyPrivate optionally qualifies relative paths from PrivateDir in
	// [partition.Store.PhysicalViewSpec].
	QualifyPrivate func(raw string) string
	// SharedUnexamined optionally labels the shared store in
	// [partition.Store.PhysicalViewSpec] when verification stops on Private
	// (defaults to "<shared>" when empty).
	SharedUnexamined string
}

// PeerOptions configures [OpenPeer] to open a sibling private directory view
// sharing base's shared directory coordination and packed-refs cache.
type PeerOptions struct {
	// PrivateDir is the peer view's private reference directory (required).
	PrivateDir string
	// AccessBoundary optionally overrides the shared Files.AccessBoundary when
	// opening PrivateDir.
	AccessBoundary string
	// QualifyPrivate optionally qualifies relative paths from PrivateDir in
	// [partition.Store.PhysicalViewSpec].
	QualifyPrivate func(raw string) string
	// SharedUnexamined optionally labels the shared store in
	// [partition.Store.PhysicalViewSpec] when verification stops on Private
	// (defaults to base's SharedUnexamined or "<shared>" when empty).
	SharedUnexamined string
}

// DefaultPartitionOptions returns standard [PartitionOptions] with
// [DefaultOptions] for the underlying files store brick(s).
func DefaultPartitionOptions() PartitionOptions {
	return PartitionOptions{
		Files: DefaultOptions(),
	}
}

// DefaultPeerOptions returns standard [PeerOptions].
func DefaultPeerOptions() PeerOptions {
	return PeerOptions{}
}

var _ partition.PeerCoordinator = (*Store)(nil)

func validatePartitionOptions(opts PartitionOptions) error {
	if _, _, _, err := validateOpenOptions(opts.SharedDir, opts.Format, opts.Files); err != nil {
		return err
	}
	if strings.IndexByte(opts.PrivateDir, 0) >= 0 {
		return &reference.StorageFailureError{Path: opts.PrivateDir, Op: "open", Err: os.ErrInvalid}
	}
	if opts.PrivateDir != "" && opts.PrivateNames == nil {
		return &reference.StorageFailureError{
			Path: opts.PrivateDir,
			Op:   "open",
			Err:  errors.New("PrivateNames is required when PrivateDir is set"),
		}
	}
	return nil
}

// OpenPartition opens an unpartitioned or two-directory partitioned files
// reference store view without creating or modifying any files.
func OpenPartition(ctx context.Context, opts PartitionOptions) (*partition.Store, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in OpenPartition is misuse")
	}
	if err := validatePartitionOptions(opts); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	cleanShared := filepath.Clean(opts.SharedDir)
	var cleanPrivate string
	if opts.PrivateDir != "" {
		cleanPrivate = filepath.Clean(opts.PrivateDir)
	}

	filesOpts := opts.Files
	filesOpts.ExcludePackedNames = partition.CombineNamePredicates(filesOpts.ExcludePackedNames, opts.PrivateNames)

	rawShared, err := Open(ctx, cleanShared, opts.Format, filesOpts)
	if err != nil {
		return nil, err
	}

	var privMatcher pattern.Matcher
	if opts.PrivateNames != nil {
		privMatcher = pattern.Func(func(raw string) bool {
			return opts.PrivateNames(reference.RawName(raw))
		})
	}

	if cleanPrivate == "" {
		return partition.New(rawShared, partition.Options{
			PrivateNames:     privMatcher,
			Validator:        filesOpts.Validator,
			SharedUnexamined: opts.SharedUnexamined,
		}), nil
	}

	isPriv := opts.PrivateNames
	isNotPriv := func(n reference.Name) bool { return !isPriv(n) }

	shared := rawShared.WithPartitionFilter(isPriv)
	privOpts := filesOpts
	privOpts.EnablePackedRefs = false
	if privOpts.RepoDir == "" {
		privOpts.RepoDir = cleanShared
	}
	if opts.PrivateAccessBoundary != "" {
		privOpts.AccessBoundary = opts.PrivateAccessBoundary
	}
	priv, err := Open(ctx, cleanPrivate, opts.Format, privOpts)
	if err != nil {
		return nil, err
	}
	if priv.StoreIdentity() == rawShared.StoreIdentity() {
		return nil, &reference.StorageFailureError{
			Path: opts.PrivateDir,
			Op:   "open",
			Err:  errors.New("private and shared reference directories must be distinct"),
		}
	}
	priv = priv.WithPartitionFilter(isNotPriv)

	return partition.New(shared, partition.Options{
		Private:          priv,
		PrivateNames:     privMatcher,
		Validator:        filesOpts.Validator,
		QualifyPrivate:   opts.QualifyPrivate,
		SharedUnexamined: opts.SharedUnexamined,
	}), nil
}

// OpenPeer opens a sibling two-directory partitioned view sharing base's shared
// directory store (including in-process coordination and packed-refs caching)
// while routing private names to opts.PrivateDir.
func OpenPeer(ctx context.Context, base *partition.Store, opts PeerOptions) (*partition.Store, error) {
	if ctx == nil {
		panic("reffiles: nil context.Context in OpenPeer is misuse")
	}
	if base == nil {
		panic("reffiles: nil base *partition.Store in OpenPeer is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if opts.PrivateDir == "" || strings.IndexByte(opts.PrivateDir, 0) >= 0 {
		return nil, &reference.StorageFailureError{Path: opts.PrivateDir, Op: "open-peer", Err: os.ErrInvalid}
	}
	_, sharedPart := base.Partitions()
	baseShared, ok := reference.UnwrapAs[*Store](sharedPart)
	if !ok {
		return nil, &reference.StorageFailureError{
			Path: opts.PrivateDir,
			Op:   "open-peer",
			Err:  errors.New("base partition shared store is not a files reference store"),
		}
	}
	if baseShared.RootDir() == "" {
		return nil, &reference.StorageFailureError{
			Path: opts.PrivateDir,
			Op:   "open-peer",
			Err:  errors.New("base partition shared store is tree-backed; OpenPeer requires a directory-backed files reference store"),
		}
	}
	privMatcher := base.PrivateNames()
	if privMatcher == nil {
		return nil, &reference.StorageFailureError{
			Path: opts.PrivateDir,
			Op:   "open-peer",
			Err:  errors.New("PrivateNames is required to open a peer partition"),
		}
	}

	isPriv := func(n reference.Name) bool { return privMatcher.Match(n.String()) }
	isNotPriv := func(n reference.Name) bool { return !privMatcher.Match(n.String()) }

	validator := base.Validator()
	shared := baseShared.BindValidator(validator).WithPartitionFilter(isPriv)

	privOpts := baseShared.openOptions()
	privOpts.Validator = validator
	privOpts.EnablePackedRefs = false
	if privOpts.RepoDir == "" {
		privOpts.RepoDir = baseShared.RootDir()
	}
	privOpts.ExcludePackedNames = partition.CombineNamePredicates(privOpts.ExcludePackedNames, isPriv)
	if opts.AccessBoundary != "" {
		privOpts.AccessBoundary = opts.AccessBoundary
	}

	cleanPrivate := filepath.Clean(opts.PrivateDir)
	priv, err := Open(ctx, cleanPrivate, base.Format(), privOpts)
	if err != nil {
		return nil, err
	}
	if priv.StoreIdentity() == baseShared.StoreIdentity() {
		return nil, &reference.StorageFailureError{
			Path: opts.PrivateDir,
			Op:   "open-peer",
			Err:  errors.New("private and shared reference directories must be distinct"),
		}
	}
	priv = priv.WithPartitionFilter(isNotPriv)

	return partition.New(shared, partition.Options{
		Private:          priv,
		PrivateNames:     privMatcher,
		Validator:        validator,
		QualifyPrivate:   opts.QualifyPrivate,
		SharedUnexamined: cmp.Or(opts.SharedUnexamined, base.PhysicalViewSpec().SharedUnexamined),
	}), nil
}

// BindPeers links private and shared files-layout [*Store] handles as symmetric
// peers with partition-routing exclusions when they address distinct stores,
// implementing [partition.PeerCoordinator].
func (s *Store) BindPeers(private, shared reference.Store, isPrivateRaw func(string) bool) (reference.Store, reference.Store, bool) {
	privBrick, okP := private.(*Store)
	sharedBrick, okS := shared.(*Store)
	if !okP || !okS || privBrick.samePhysicalStore(sharedBrick) {
		return nil, nil, false
	}
	if isPrivateRaw != nil {
		if privBrick.partitionFilter == nil {
			privBrick = privBrick.WithPartitionFilter(func(n reference.Name) bool { return !isPrivateRaw(n.String()) })
		}
		if sharedBrick.partitionFilter == nil {
			sharedBrick = sharedBrick.WithPartitionFilter(func(n reference.Name) bool { return isPrivateRaw(n.String()) })
		}
	}
	bp, bs := BindPeerPair(privBrick, sharedBrick)
	return bp, bs, true
}

func scopeOverlayPair(private, shared reference.Store, isPrivateRaw func(string) bool) (*Store, *Store) {
	privBrick, _ := reference.UnwrapAs[*Store](private)
	sharedBrick, _ := reference.UnwrapAs[*Store](shared)
	if isPrivateRaw != nil && privBrick != nil && sharedBrick != nil {
		rebound := false
		if privBrick.partitionFilter == nil {
			privBrick = privBrick.WithPartitionFilter(func(n reference.Name) bool { return !isPrivateRaw(n.String()) })
			rebound = true
		}
		if sharedBrick.partitionFilter == nil {
			sharedBrick = sharedBrick.WithPartitionFilter(func(n reference.Name) bool { return isPrivateRaw(n.String()) })
			rebound = true
		}
		if rebound {
			privBrick, sharedBrick = BindPeerPair(privBrick, sharedBrick)
		}
	}
	return privBrick, sharedBrick
}

// OverlayBatch executes a coordinated [reference.Batch] across private and
// shared files-layout bricks, implementing [partition.PeerCoordinator].
func (s *Store) OverlayBatch(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	validator reference.Validator,
	batch reference.Batch,
) (reference.BatchResult, error) {
	privBrick, sharedBrick := scopeOverlayPair(private, shared, isPrivateRaw)
	return ApplyOverlayBatch(ctx, privBrick, sharedBrick, isPrivateRaw, validator, batch)
}

// OverlayBatchWithLog executes a coordinated [reflog.Batch] across private and
// shared files-layout bricks, implementing [partition.PeerCoordinator].
func (s *Store) OverlayBatchWithLog(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	validator reference.Validator,
	batch reflog.Batch,
) (reflog.BatchResult, error) {
	privBrick, sharedBrick := scopeOverlayPair(private, shared, isPrivateRaw)
	return ApplyOverlayBatchWithLog(ctx, privBrick, sharedBrick, isPrivateRaw, validator, batch)
}

// OverlayTransfer executes a coordinated [reflog.TransferRequest] across private
// and shared files-layout bricks, implementing [partition.PeerCoordinator].
func (s *Store) OverlayTransfer(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	props reflog.Properties,
	req reflog.TransferRequest,
) (reflog.Result, error) {
	privBrick, sharedBrick := scopeOverlayPair(private, shared, isPrivateRaw)
	route := partition.RouteOverlayTransfer(privBrick, sharedBrick, isPrivateRaw, props, req)
	res, err := route.SourceOwner.Transfer(ctx, TransferOptions{
		TransferRequest: req,
		DestStore:       route.DestOwner,
		SymrefStore:     route.SymrefOwner,
		OtherViewStore:  route.OtherView,
	})
	return res.History, err
}
