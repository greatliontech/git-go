package gitdir

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const (
	serverInfoStepRefs     = "info/refs"
	serverInfoStepPacks    = "objects/info/packs"
	serverInfoStepRevCache = "info/rev-cache"
)

func allServerInfoSteps() []string {
	return []string{serverInfoStepRefs, serverInfoStepPacks, serverInfoStepRevCache}
}

func (s *ObjectStore) sharedPermMode() fsio.SharedPerm {
	if s == nil {
		return fsio.SharedPerm{}
	}
	return s.sharedPerm
}

// PackInventory lists the local packfile basenames (`pack-<hex>.pack`) present
// in an object directory for [UpdateServerInfo].
type PackInventory interface {
	PackNames(ctx context.Context) ([]string, error)
}

// PackInventoryFunc adapts an ordinary function to [PackInventory].
type PackInventoryFunc func(ctx context.Context) ([]string, error)

// PackNames invokes f(ctx), or fails with [*object.CapabilityUnavailableError]
// if f is nil.
func (f PackInventoryFunc) PackNames(ctx context.Context) ([]string, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in PackInventoryFunc.PackNames is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.PackInventory",
			Subject:    "PackInventoryFunc.PackNames",
		}
	}
	return f(ctx)
}

// ServerInfoOptions configures [UpdateServerInfo] and
// [UpdateRepositoryServerInfo].
//
// Zero-value scalar fields carry literal false semantics (`Force: false` skips
// rewriting unchanged files). Use [DefaultServerInfoOptions] for explicit
// defaults.
type ServerInfoOptions struct {
	Force bool
}

// DefaultServerInfoOptions returns standard [ServerInfoOptions].
func DefaultServerInfoOptions() ServerInfoOptions {
	return ServerInfoOptions{}
}

// ServerInfoReport summarizes the outcome of [UpdateServerInfo] and
// [UpdateRepositoryServerInfo].
type ServerInfoReport struct {
	Written     []string
	Unchanged   []string
	Removed     []string
	Completed   []string
	Failed      string
	Uncertain   []string
	Unattempted []string
}

// OpenStatic opens a read-only [static.View] over a confined [filetree.Reader]
// without directory enumeration, local-path discovery, worktree registry
// loading, or configuration requirements.
func OpenStatic(ctx context.Context, tree filetree.Reader, opts static.OpenOptions) (*static.View, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in OpenStatic is misuse")
	}
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return nil, &object.InvalidIDError{Format: opts.Format}
	}
	if err := validateStaticBounds(opts.Bounds); err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "filetree.Reader",
			Subject:    "gitdir.OpenStatic",
		}
	}
	reader := static.PathReaderFunc(func(rCtx context.Context, path string) ([]byte, error) {
		data, err := tree.ReadFile(rCtx, path)
		if err == nil {
			return data, nil
		}
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, urlpolicy.ErrURLRefused) ||
			errors.Is(err, filetree.ErrOutsideRoot) {
			return nil, err
		}
		if errors.Is(err, filetree.ErrNoEntry) {
			return nil, &static.NoEntryError{Path: path, Cause: err}
		}
		return nil, &static.CarrierFailureError{Path: path, Cause: err}
	})
	return static.Open(ctx, reader, opts)
}

func validateStaticBounds(b static.DecodeBounds) error {
	switch {
	case b.MaxBytes < 0:
		return &static.InvalidOptionsError{Field: "Bounds.MaxBytes", Value: strconv.FormatInt(b.MaxBytes, 10), Reason: "must be non-negative"}
	case b.MaxLines < 0:
		return &static.InvalidOptionsError{Field: "Bounds.MaxLines", Value: strconv.Itoa(b.MaxLines), Reason: "must be non-negative"}
	case b.MaxRecords < 0:
		return &static.InvalidOptionsError{Field: "Bounds.MaxRecords", Value: strconv.Itoa(b.MaxRecords), Reason: "must be non-negative"}
	default:
		return nil
	}
}

// UpdateServerInfo generates and validates `info/refs` and `objects/info/packs`
// before publishing either, then atomically updates `info/refs` in commonTree,
// `info/packs` in objectsTree, and removes `info/rev-cache` in commonTree.
func UpdateServerInfo(
	ctx context.Context,
	refs static.ReferenceSource,
	objs object.Reader,
	packs PackInventory,
	commonTree filetree.Tree,
	objectsTree filetree.Tree,
	opts ServerInfoOptions,
) (ServerInfoReport, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in UpdateServerInfo is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, err
	}

	if refs == nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "static.ReferenceSource",
			Subject:    "gitdir.UpdateServerInfo",
		}
	}
	if objs == nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "gitdir.UpdateServerInfo",
		}
	}
	if packs == nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "gitdir.PackInventory",
			Subject:    "gitdir.UpdateServerInfo",
		}
	}
	if fn, ok := packs.(PackInventoryFunc); ok && fn == nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "gitdir.PackInventory",
			Subject:    "gitdir.UpdateServerInfo",
		}
	}
	if commonTree == nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "filetree.Tree(common)",
			Subject:    "gitdir.UpdateServerInfo",
		}
	}
	if objectsTree == nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "filetree.Tree(objects)",
			Subject:    "gitdir.UpdateServerInfo",
		}
	}

	// Preflight: generate both complete advertisements and probe existing files and
	// rev-cache BEFORE publishing either.
	infoRefsBytes, err := static.EncodeInfoRefs(ctx, refs, objs)
	if err != nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, err
	}
	packList, err := packs.PackNames(ctx)
	if err != nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, err
	}

	var (
		oldRefsBytes   []byte
		oldRefsExists  bool
		oldPacksBytes  []byte
		oldPacksExists bool
	)
	if fi, lErr := commonTree.Lstat(ctx, "info"); lErr == nil {
		if fi.Kind != filetree.KindDirectory {
			if fi.Kind == filetree.KindSymlink {
				return ServerInfoReport{Unattempted: allServerInfoSteps()}, &filetree.OutsideRootError{
					Path:   "info",
					Reason: "info is a symbolic link",
				}
			}
			return ServerInfoReport{Unattempted: allServerInfoSteps()}, &StorageFailureError{
				Path:  "info",
				Op:    "lstat",
				Cause: errors.New("info is not a directory"),
			}
		}
	} else if !errors.Is(lErr, filetree.ErrNoEntry) {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, mapServerInfoTreeErr("info", "lstat", lErr)
	}
	if fi, lErr := objectsTree.Lstat(ctx, "info"); lErr == nil {
		if fi.Kind != filetree.KindDirectory {
			if fi.Kind == filetree.KindSymlink {
				return ServerInfoReport{Unattempted: allServerInfoSteps()}, &filetree.OutsideRootError{
					Path:   "objects/info",
					Reason: "objects/info is a symbolic link",
				}
			}
			return ServerInfoReport{Unattempted: allServerInfoSteps()}, &StorageFailureError{
				Path:  "objects/info",
				Op:    "lstat",
				Cause: errors.New("objects/info is not a directory"),
			}
		}
	} else if !errors.Is(lErr, filetree.ErrNoEntry) {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, mapServerInfoTreeErr("objects/info", "lstat", lErr)
	}
	if fi, lErr := commonTree.Lstat(ctx, "info/refs"); lErr == nil && fi.Kind == filetree.KindDirectory {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &StorageFailureError{
			Path:  serverInfoStepRefs,
			Op:    "lstat",
			Cause: errors.New("info/refs is a directory"),
		}
	} else if lErr != nil && !errors.Is(lErr, filetree.ErrNoEntry) {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, mapServerInfoTreeErr(serverInfoStepRefs, "lstat", lErr)
	}
	if b, rErr := commonTree.ReadFile(ctx, "info/refs"); rErr == nil {
		oldRefsBytes = b
		oldRefsExists = true
	} else if !errors.Is(rErr, filetree.ErrNoEntry) {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, mapServerInfoTreeErr(serverInfoStepRefs, "read", rErr)
	}

	if fi, lErr := objectsTree.Lstat(ctx, "info/packs"); lErr == nil && fi.Kind == filetree.KindDirectory {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &StorageFailureError{
			Path:  serverInfoStepPacks,
			Op:    "lstat",
			Cause: errors.New("objects/info/packs is a directory"),
		}
	} else if lErr != nil && !errors.Is(lErr, filetree.ErrNoEntry) {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, mapServerInfoTreeErr(serverInfoStepPacks, "lstat", lErr)
	}
	if b, rErr := objectsTree.ReadFile(ctx, "info/packs"); rErr == nil {
		oldPacksBytes = b
		oldPacksExists = true
	} else if !errors.Is(rErr, filetree.ErrNoEntry) {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, mapServerInfoTreeErr(serverInfoStepPacks, "read", rErr)
	}

	orderedPacks := static.OrderInfoPacks(oldPacksBytes, oldPacksExists, packList)
	infoPacksBytes := static.FormatInfoPacks(orderedPacks)

	if fi, lErr := commonTree.Lstat(ctx, "info/rev-cache"); lErr == nil {
		if fi.Kind == filetree.KindDirectory {
			return ServerInfoReport{Unattempted: allServerInfoSteps()}, &StorageFailureError{
				Path:  serverInfoStepRevCache,
				Op:    "lstat",
				Cause: errors.New("info/rev-cache is a directory"),
			}
		}
	} else if !errors.Is(lErr, filetree.ErrNoEntry) {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, mapServerInfoTreeErr(serverInfoStepRevCache, "lstat", lErr)
	}

	var report ServerInfoReport
	writeOpts := filetree.WriteOptions{
		CreateParents: true,
	}

	// Step 1: info/refs in commonTree.
	if err := checkContext(ctx); err != nil {
		report.Unattempted = []string{serverInfoStepRefs, serverInfoStepPacks, serverInfoStepRevCache}
		return report, err
	}
	if !opts.Force && oldRefsExists && bytes.Equal(oldRefsBytes, infoRefsBytes) {
		report.Unchanged = append(report.Unchanged, serverInfoStepRefs)
		report.Completed = append(report.Completed, serverInfoStepRefs)
	} else {
		if pErr := commonTree.PublishFile(ctx, "info/refs", infoRefsBytes, writeOpts); pErr != nil {
			if errors.Is(pErr, filetree.ErrOutcomeUnknown) {
				report.Uncertain = []string{serverInfoStepRefs}
				report.Unattempted = []string{serverInfoStepPacks, serverInfoStepRevCache}
				return report, &OutcomeUnknownError{
					Path:      serverInfoStepRefs,
					Op:        "publish",
					Completed: slices.Clone(report.Completed),
					Uncertain: []string{serverInfoStepRefs},
					Cause:     pErr,
				}
			}
			report.Failed = serverInfoStepRefs
			report.Unattempted = []string{serverInfoStepPacks, serverInfoStepRevCache}
			return report, mapServerInfoTreeErr(serverInfoStepRefs, "publish", pErr)
		}
		report.Written = append(report.Written, serverInfoStepRefs)
		report.Completed = append(report.Completed, serverInfoStepRefs)
	}

	// Step 2: info/packs in objectsTree (reported as "objects/info/packs").
	if err := checkContext(ctx); err != nil {
		report.Unattempted = []string{serverInfoStepPacks, serverInfoStepRevCache}
		return report, err
	}
	if !opts.Force && oldPacksExists && bytes.Equal(oldPacksBytes, infoPacksBytes) {
		report.Unchanged = append(report.Unchanged, serverInfoStepPacks)
		report.Completed = append(report.Completed, serverInfoStepPacks)
	} else {
		if pErr := objectsTree.PublishFile(ctx, "info/packs", infoPacksBytes, writeOpts); pErr != nil {
			if errors.Is(pErr, filetree.ErrOutcomeUnknown) {
				report.Uncertain = []string{serverInfoStepPacks}
				report.Unattempted = []string{serverInfoStepRevCache}
				return report, &OutcomeUnknownError{
					Path:      serverInfoStepPacks,
					Op:        "publish",
					Completed: slices.Clone(report.Completed),
					Uncertain: []string{serverInfoStepPacks},
					Cause:     pErr,
				}
			}
			report.Failed = serverInfoStepPacks
			report.Unattempted = []string{serverInfoStepRevCache}
			return report, mapServerInfoTreeErr(serverInfoStepPacks, "publish", pErr)
		}
		report.Written = append(report.Written, serverInfoStepPacks)
		report.Completed = append(report.Completed, serverInfoStepPacks)
	}

	// Step 3: remove info/rev-cache in commonTree.
	if err := checkContext(ctx); err != nil {
		report.Unattempted = []string{serverInfoStepRevCache}
		return report, err
	}
	if rmErr := commonTree.Remove(ctx, "info/rev-cache"); rmErr != nil {
		if errors.Is(rmErr, filetree.ErrNoEntry) {
			report.Unchanged = append(report.Unchanged, serverInfoStepRevCache)
			report.Completed = append(report.Completed, serverInfoStepRevCache)
		} else if errors.Is(rmErr, filetree.ErrOutcomeUnknown) {
			report.Uncertain = []string{serverInfoStepRevCache}
			return report, &OutcomeUnknownError{
				Path:      serverInfoStepRevCache,
				Op:        "remove",
				Completed: slices.Clone(report.Completed),
				Uncertain: []string{serverInfoStepRevCache},
				Cause:     rmErr,
			}
		} else {
			report.Failed = serverInfoStepRevCache
			return report, mapServerInfoTreeErr(serverInfoStepRevCache, "remove", rmErr)
		}
	} else {
		report.Removed = append(report.Removed, serverInfoStepRevCache)
		report.Completed = append(report.Completed, serverInfoStepRevCache)
	}

	return report, nil
}

func resolveRepoSharedPerm(repo *repository.Repository) fsio.SharedPerm {
	type sharedPermProvider interface {
		sharedPermMode() fsio.SharedPerm
	}
	if objStore, ok := object.UnwrapAs[sharedPermProvider](repo.RawObjects()); ok && objStore != nil {
		return objStore.sharedPermMode()
	}
	if refStore, ok := reference.UnwrapAs[*ReferenceStore](repo.RawReferences()); ok && refStore != nil {
		snap := refStore.openConfigSnapshot().opts
		perm := snap.Files.Perm
		if perm.IsUmask() {
			perm = snap.Reftable.Perm
		}
		return perm
	}
	return fsio.SharedPerm{}
}

// UpdateRepositoryServerInfo updates `info/refs`, `<objectsDir>/info/packs`,
// and removes `info/rev-cache` for a directory-backed [repository.Repository].
func UpdateRepositoryServerInfo(
	ctx context.Context,
	repo *repository.Repository,
	opts ServerInfoOptions,
) (ServerInfoReport, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context in UpdateRepositoryServerInfo is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, err
	}
	if repo == nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "repository.Repository",
			Subject:    "gitdir.UpdateRepositoryServerInfo",
		}
	}
	reg, ok := RegistryOf(repo)
	if !ok || reg == nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "gitdir.Layout",
			Subject:    "gitdir.UpdateRepositoryServerInfo",
		}
	}
	layout := reg.Layout()
	if layout.CommonDir == "" || layout.ObjectsDir == "" {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "gitdir.Layout",
			Subject:    "gitdir.UpdateRepositoryServerInfo",
		}
	}

	packs, hasPacks := object.UnwrapAs[PackInventory](repo.RawObjects())
	if !hasPacks || packs == nil {
		packs, hasPacks = object.UnwrapAs[PackInventory](repo.Objects())
	}
	if !hasPacks || packs == nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &object.CapabilityUnavailableError{
			Capability: "gitdir.PackInventory",
			Subject:    "gitdir.UpdateRepositoryServerInfo",
		}
	}

	perm := resolveRepoSharedPerm(repo)

	commonTree, err := filetree.OpenOS(layout.CommonDir, filetree.OSOptions{Perm: perm})
	if err != nil {
		return ServerInfoReport{Unattempted: allServerInfoSteps()}, &StorageFailureError{
			Path:  layout.CommonDir,
			Op:    "open-tree",
			Cause: err,
		}
	}
	defer func() { _ = commonTree.Close() }()

	var objectsTree filetree.Tree = commonTree
	if filepath.Clean(layout.ObjectsDir) != filepath.Clean(layout.CommonDir) {
		openedObjTree, oErr := filetree.OpenOS(layout.ObjectsDir, filetree.OSOptions{Perm: perm})
		if oErr != nil {
			return ServerInfoReport{Unattempted: allServerInfoSteps()}, &StorageFailureError{
				Path:  layout.ObjectsDir,
				Op:    "open-tree",
				Cause: oErr,
			}
		}
		defer func() { _ = openedObjTree.Close() }()
		objectsTree = openedObjTree
	}

	var refsSource static.ReferenceSource = repo.References()
	if layout.IsLinkedWorktree() {
		refsSource = reg.mainReferenceView()
	}
	return UpdateServerInfo(ctx, refsSource, repo.RawObjects(), packs, commonTree, objectsTree, opts)
}

// OpenLayoutCommonTree opens a confined [filetree.Tree] rooted at layout's
// common Git directory without requiring an assembled [*repository.Repository],
// honoring perm.
func OpenLayoutCommonTree(layout Layout, perm fsio.SharedPerm) (filetree.Tree, error) {
	if layout.CommonDir == "" {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.Layout",
			Subject:    "gitdir.OpenLayoutCommonTree",
		}
	}
	commonTree, err := filetree.OpenOS(layout.CommonDir, filetree.OSOptions{Perm: perm})
	if err != nil {
		return nil, &StorageFailureError{
			Path:  layout.CommonDir,
			Op:    "open-tree",
			Cause: err,
		}
	}
	return commonTree, nil
}

// OpenCommonTree opens a confined [filetree.Tree] rooted at repo's common Git
// directory (including when repo was opened from a linked worktree), honoring
// shared-repository permissions.
func OpenCommonTree(repo *repository.Repository) (filetree.Tree, error) {
	if repo == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "repository.Repository",
			Subject:    "gitdir.OpenCommonTree",
		}
	}
	reg, ok := RegistryOf(repo)
	if !ok || reg == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.Layout",
			Subject:    "gitdir.OpenCommonTree",
		}
	}
	layout := reg.Layout()
	if layout.CommonDir == "" {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.Layout",
			Subject:    "gitdir.OpenCommonTree",
		}
	}
	return OpenLayoutCommonTree(layout, resolveRepoSharedPerm(repo))
}

// OpenObjectsTree opens a confined [filetree.Tree] rooted at repo's object
// directory, honoring shared-repository permissions.
func OpenObjectsTree(repo *repository.Repository) (filetree.Tree, error) {
	if repo == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "repository.Repository",
			Subject:    "gitdir.OpenObjectsTree",
		}
	}
	reg, ok := RegistryOf(repo)
	if !ok || reg == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.Layout",
			Subject:    "gitdir.OpenObjectsTree",
		}
	}
	layout := reg.Layout()
	if layout.ObjectsDir == "" {
		return nil, &object.CapabilityUnavailableError{
			Capability: "gitdir.Layout",
			Subject:    "gitdir.OpenObjectsTree",
		}
	}
	objTree, err := filetree.OpenOS(layout.ObjectsDir, filetree.OSOptions{Perm: resolveRepoSharedPerm(repo)})
	if err != nil {
		return nil, &StorageFailureError{
			Path:  layout.ObjectsDir,
			Op:    "open-tree",
			Cause: err,
		}
	}
	return objTree, nil
}

func mapServerInfoTreeErr(path, op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, ErrStorageFailure) ||
		errors.Is(err, object.ErrCapabilityUnavailable) ||
		errors.Is(err, filetree.ErrOutsideRoot) ||
		errors.Is(err, urlpolicy.ErrURLRefused) {
		return err
	}
	return &StorageFailureError{
		Path:  path,
		Op:    op,
		Cause: err,
	}
}
