package refreftable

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

// PartitionOptions configures [OpenPartition] for a reftable-layout reference
// view over a shared table stack and an optional private overlay table stack.
// Zero-value fields carry no implicit .git layout defaults: PrivateNames is nil
// unless explicitly supplied by the caller, and SharedUnexamined defaults to
// "<shared>" when empty.
type PartitionOptions struct {
	// PrivateStackDir is the optional private reftable stack directory. Empty
	// opens an unpartitioned single-stack shared view.
	PrivateStackDir string
	// SharedStackDir is the shared reftable stack directory (required).
	SharedStackDir string
	// Format is the repository's object hash format (SHA1 or SHA256).
	Format object.Format
	// Reftable configures the underlying reftable stack brick(s).
	Reftable Options
	// PrivateNames classifies reference names routed to PrivateStackDir
	// (returning true for private names). Required when PrivateStackDir is non-empty.
	PrivateNames func(reference.Name) bool
	// QualifyPrivate optionally qualifies reference names from PrivateStackDir
	// in [partition.Store.PhysicalViewSpec].
	QualifyPrivate func(raw string) string
	// PrivateStackLabel optionally labels PrivateStackDir's table paths in
	// [partition.Store.PhysicalViewSpec].
	PrivateStackLabel string
	// SharedUnexamined optionally labels the shared stack in
	// [partition.Store.PhysicalViewSpec] when verification stops on Private
	// (defaults to "<shared>" when empty).
	SharedUnexamined string
}

// PeerOptions configures [OpenPeer] to open a sibling private stack view
// sharing base's shared stack coordination.
type PeerOptions struct {
	// PrivateStackDir is the peer view's private reftable stack directory (required).
	PrivateStackDir string
	// QualifyPrivate optionally qualifies reference names from PrivateStackDir
	// in [partition.Store.PhysicalViewSpec].
	QualifyPrivate func(raw string) string
	// PrivateStackLabel optionally labels PrivateStackDir's table paths in
	// [partition.Store.PhysicalViewSpec].
	PrivateStackLabel string
	// SharedUnexamined optionally labels the shared stack in
	// [partition.Store.PhysicalViewSpec] when verification stops on Private
	// (defaults to base's SharedUnexamined or "<shared>" when empty).
	SharedUnexamined string
}

// DefaultPartitionOptions returns standard [PartitionOptions] with
// [DefaultOptions] for the underlying reftable stack(s).
func DefaultPartitionOptions() PartitionOptions {
	return PartitionOptions{
		Reftable: DefaultOptions(),
	}
}

// DefaultPeerOptions returns standard [PeerOptions].
func DefaultPeerOptions() PeerOptions {
	return PeerOptions{}
}

var _ partition.PeerCoordinator = (*Store)(nil)

func validatePartitionOptions(opts PartitionOptions) error {
	if !opts.Format.Valid() {
		return &object.InvalidIDError{Format: opts.Format}
	}
	if err := ValidateOptions(opts.Reftable); err != nil {
		return err
	}
	if opts.SharedStackDir == "" || strings.IndexByte(opts.SharedStackDir, 0) >= 0 {
		return &reference.StorageFailureError{Path: opts.SharedStackDir, Op: "open", Err: os.ErrInvalid}
	}
	if strings.IndexByte(opts.PrivateStackDir, 0) >= 0 {
		return &reference.StorageFailureError{Path: opts.PrivateStackDir, Op: "open", Err: os.ErrInvalid}
	}
	if opts.PrivateStackDir != "" && opts.PrivateNames == nil {
		return &reference.StorageFailureError{
			Path: opts.PrivateStackDir,
			Op:   "open",
			Err:  errors.New("PrivateNames is required when PrivateStackDir is set"),
		}
	}
	return nil
}

// OpenPartition opens an unpartitioned single-stack or two-stack partitioned
// reftable reference store view without writing, compacting, or removing files.
func OpenPartition(ctx context.Context, opts PartitionOptions) (*partition.Store, error) {
	if ctx == nil {
		panic("refreftable: nil context.Context in OpenPartition is misuse")
	}
	if err := validatePartitionOptions(opts); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cleanShared := filepath.Clean(opts.SharedStackDir)
	var cleanPrivate string
	if opts.PrivateStackDir != "" {
		cleanPrivate = filepath.Clean(opts.PrivateStackDir)
	}

	reftableOpts := opts.Reftable

	rawShared, err := Open(ctx, cleanShared, opts.Format, reftableOpts)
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
			Validator:        reftableOpts.Validator,
			SharedUnexamined: opts.SharedUnexamined,
		}), nil
	}

	isPriv := opts.PrivateNames
	isNotPriv := func(n reference.Name) bool { return !isPriv(n) }

	shared := rawShared.WithPartitionFilter(isPriv)
	priv, err := Open(ctx, cleanPrivate, opts.Format, reftableOpts)
	if err != nil {
		_ = rawShared.Close()
		return nil, err
	}
	if priv.StoreIdentity() == rawShared.StoreIdentity() {
		_ = priv.Close()
		_ = rawShared.Close()
		return nil, &reference.StorageFailureError{
			Path: opts.PrivateStackDir,
			Op:   "open",
			Err:  errors.New("private and shared reftable stacks must be distinct"),
		}
	}
	priv = priv.WithPartitionFilter(isNotPriv)

	return partition.New(shared, partition.Options{
		Private:           priv,
		PrivateNames:      privMatcher,
		Validator:         reftableOpts.Validator,
		QualifyPrivate:    opts.QualifyPrivate,
		PrivateStackLabel: opts.PrivateStackLabel,
		SharedUnexamined:  opts.SharedUnexamined,
	}), nil
}

// OpenPeer opens a sibling two-stack partitioned view sharing base's shared
// reftable stack (including in-process whole-operation serialization) while
// routing private names to opts.PrivateStackDir.
func OpenPeer(ctx context.Context, base *partition.Store, opts PeerOptions) (*partition.Store, error) {
	if ctx == nil {
		panic("refreftable: nil context.Context in OpenPeer is misuse")
	}
	if base == nil {
		panic("refreftable: nil base *partition.Store in OpenPeer is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.PrivateStackDir == "" || strings.IndexByte(opts.PrivateStackDir, 0) >= 0 {
		return nil, &reference.StorageFailureError{Path: opts.PrivateStackDir, Op: "open-peer", Err: os.ErrInvalid}
	}
	_, sharedPart := base.Partitions()
	baseShared, ok := reference.UnwrapAs[*Store](sharedPart)
	if !ok {
		return nil, &reference.StorageFailureError{
			Path: opts.PrivateStackDir,
			Op:   "open-peer",
			Err:  errors.New("base partition shared store is not a reftable reference store"),
		}
	}
	privMatcher := base.PrivateNames()
	if privMatcher == nil {
		return nil, &reference.StorageFailureError{
			Path: opts.PrivateStackDir,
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
	cleanPrivate := filepath.Clean(opts.PrivateStackDir)
	priv, err := Open(ctx, cleanPrivate, base.Format(), privOpts)
	if err != nil {
		return nil, err
	}
	if priv.StoreIdentity() == baseShared.StoreIdentity() {
		_ = priv.Close()
		return nil, &reference.StorageFailureError{
			Path: opts.PrivateStackDir,
			Op:   "open-peer",
			Err:  errors.New("private and shared reftable stacks must be distinct"),
		}
	}
	priv = priv.WithPartitionFilter(isNotPriv)

	return partition.New(shared, partition.Options{
		Private:           priv,
		PrivateNames:      privMatcher,
		Validator:         validator,
		QualifyPrivate:    opts.QualifyPrivate,
		PrivateStackLabel: opts.PrivateStackLabel,
		SharedUnexamined:  cmp.Or(opts.SharedUnexamined, base.PhysicalViewSpec().SharedUnexamined),
	}), nil
}

// BindPeers verifies that private and shared are distinct reftable [*Store]
// stacks and scopes unscoped bricks with partition-routing exclusions so
// [partition.Store] activates native two-stack overlay coordination,
// implementing [partition.PeerCoordinator].
func (s *Store) BindPeers(private, shared reference.Store, isPrivateRaw func(string) bool) (reference.Store, reference.Store, bool) {
	privBrick, okP := private.(*Store)
	sharedBrick, okS := shared.(*Store)
	if !okP || !okS || privBrick.StoreIdentity() == sharedBrick.StoreIdentity() {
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
	return privBrick, sharedBrick, true
}

func scopeOverlayPair(private, shared reference.Store, isPrivateRaw func(string) bool) (*Store, *Store) {
	privBrick, _ := reference.UnwrapAs[*Store](private)
	sharedBrick, _ := reference.UnwrapAs[*Store](shared)
	if isPrivateRaw != nil && privBrick != nil && sharedBrick != nil {
		if privBrick.partitionFilter == nil {
			privBrick = privBrick.WithPartitionFilter(func(n reference.Name) bool { return !isPrivateRaw(n.String()) })
		}
		if sharedBrick.partitionFilter == nil {
			sharedBrick = sharedBrick.WithPartitionFilter(func(n reference.Name) bool { return isPrivateRaw(n.String()) })
		}
	}
	return privBrick, sharedBrick
}

// OverlayBatch executes a coordinated [reference.Batch] across private and
// shared reftable stack bricks, implementing [partition.PeerCoordinator].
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
// shared reftable stack bricks, implementing [partition.PeerCoordinator].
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
// and shared reftable stack bricks, implementing [partition.PeerCoordinator].
func (s *Store) OverlayTransfer(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	props reflog.Properties,
	req reflog.TransferRequest,
) (reflog.Result, error) {
	privBrick, sharedBrick := scopeOverlayPair(private, shared, isPrivateRaw)
	route := partition.RouteOverlayTransfer(privBrick, sharedBrick, isPrivateRaw, props, req)
	return route.SourceOwner.Transfer(ctx, req, TransferOptions{
		DestStore:      route.DestOwner,
		SymrefStore:    route.SymrefOwner,
		OtherViewStore: route.OtherView,
	})
}
