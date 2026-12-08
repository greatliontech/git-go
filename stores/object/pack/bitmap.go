package objpack

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/revision/bitmap"
)

const maxConsistentBitmapReads = 8

var (
	_ object.Formatter = (*Packfile)(nil)
	_ bitmap.Source    = (*Packfile)(nil)
)

// Format returns the object hash format of p, or [object.FormatUnset] if p is nil.
func (p *Packfile) Format() object.Format {
	if p == nil {
		return object.FormatUnset
	}
	return p.format
}

// PackBitmapFilename returns the "<stem>.bitmap" sidecar filename sharing stem
// with its pack and pack index files.
func PackBitmapFilename(stem string) string {
	return pack.TrimStem(stem) + ".bitmap"
}

// PackBitmapTreePath returns the object-directory-relative "pack/<stem>.bitmap"
// path for stem.
func PackBitmapTreePath(stem string) string {
	return "pack/" + PackBitmapFilename(stem)
}

// BitmapOpenOptions configures pack .bitmap sidecar opening using plain scalar
// fields whose zero values select [bitmap.DamageFallback] and reverse-index
// loading disabled. Use [DefaultBitmapOpenOptions] for standard defaults.
type BitmapOpenOptions struct {
	Damage           bitmap.DamagePolicy
	ReadReverseIndex bool
	IgnoreCorruptRev bool
}

// DefaultBitmapOpenOptions returns [BitmapOpenOptions] initialized with
// [bitmap.DamageFallback] and reverse-index validation enabled.
func DefaultBitmapOpenOptions() BitmapOpenOptions {
	return BitmapOpenOptions{
		Damage:           bitmap.DamageFallback,
		ReadReverseIndex: true,
	}
}

// BitmapOpenResult reports the outcome of opening a pack .bitmap sidecar.
type BitmapOpenResult struct {
	Absent  bool
	Ignored bool
	Path    string
	Space   *bitmap.PositionSpace
	File    *bitmap.File
	Family  *bitmap.Family
}

// BitmapWriteOptions configures pack .bitmap generation and atomic publication.
type BitmapWriteOptions struct {
	Build             bitmap.WriteOptions
	ScanTargetCommits bool
	ReadReverseIndex  bool
	IgnoreCorruptRev  bool

	afterRename func()
	syncDir     func(string) error
}

// DefaultBitmapWriteOptions returns [BitmapWriteOptions] initialized with
// [bitmap.DefaultWriteOptions], ScanTargetCommits enabled, and reverse-index
// validation enabled.
func DefaultBitmapWriteOptions() BitmapWriteOptions {
	return BitmapWriteOptions{
		Build:             bitmap.DefaultWriteOptions(),
		ScanTargetCommits: true,
		ReadReverseIndex:  true,
	}
}

// Validate checks that o holds valid bitmap build option values.
func (o BitmapWriteOptions) Validate() error {
	return bitmap.ValidateWriteOptions(o.Build)
}

// BitmapUpdateSummary records the file paths written, rewritten, superseded,
// and removed by a pack bitmap write operation. Removed is always empty because
// pack and sidecar retirement is a separate operation.
type BitmapUpdateSummary struct {
	Written    []string
	Rewritten  []string
	Superseded []string
	Removed    []string
}

// BitmapWriteResult reports the outcome of publishing a pack .bitmap sidecar.
type BitmapWriteResult struct {
	Path             string
	Checksum         object.ID
	TargetChecksum   object.ID
	File             *bitmap.File
	Family           *bitmap.Family
	SelectedCommits  []object.ID
	PseudoMergeCount uint32
	Summary          BitmapUpdateSummary
}

// BitmapVerifyOptions configures pack .bitmap verification.
type BitmapVerifyOptions struct {
	VerifyAgainstObjects bool
	ReadReverseIndex     bool
	IgnoreCorruptRev     bool
}

// DefaultBitmapVerifyOptions returns [BitmapVerifyOptions] with object-closure
// verification and reverse-index validation enabled.
func DefaultBitmapVerifyOptions() BitmapVerifyOptions {
	return BitmapVerifyOptions{
		VerifyAgainstObjects: true,
		ReadReverseIndex:     true,
	}
}

// BitmapFamily implements [bitmap.Source] on p, returning nil when no .bitmap
// sidecar exists and returning [*object.CorruptError] when the .bitmap or its
// target pack index association is damaged.
func (p *Packfile) BitmapFamily(ctx context.Context) (*bitmap.Family, error) {
	res, err := p.OpenBitmap(ctx, BitmapOpenOptions{
		Damage:           bitmap.DamageError,
		ReadReverseIndex: true,
		IgnoreCorruptRev: true,
	})
	if err != nil || res.Absent {
		return nil, err
	}
	return res.Family, nil
}

// OpenBitmap opens and validates the .bitmap sidecar beside p on disk without
// mutating any stored file.
func (p *Packfile) OpenBitmap(ctx context.Context, opts BitmapOpenOptions) (BitmapOpenResult, error) {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	if p != nil && strings.ContainsRune(p.idxPath, '\x00') {
		return BitmapOpenResult{}, &filetree.OutsideRootError{
			Path:   p.idxPath,
			Reason: "invalid host path",
		}
	}
	if p == nil || p.idx == nil || p.idxPath == "" {
		return BitmapOpenResult{}, &object.CapabilityUnavailableError{
			Capability: "objpack.Packfile",
			Subject:    "objpack.Packfile.OpenBitmap",
		}
	}
	if !opts.Damage.Valid() {
		return BitmapOpenResult{}, &bitmap.InvalidOptionsError{
			Option: "Damage",
			Value:  fmt.Sprintf("%d", opts.Damage),
			Reason: "unknown bitmap damage policy",
		}
	}
	if !p.format.Valid() {
		return BitmapOpenResult{}, &object.InvalidIDError{Format: p.format}
	}
	if err := ctx.Err(); err != nil {
		return BitmapOpenResult{}, err
	}

	bmHostPath := p.bitmapPath
	if bmHostPath == "" {
		bmHostPath = strings.TrimSuffix(p.idxPath, ".idx") + ".bitmap"
	}
	bindOwnerIfActive := func(res BitmapOpenResult) {
		if res.Family == nil || res.Space == nil || res.Space.NumLayers() != 1 || p.closeState == nil {
			return
		}
		targetSum := res.Space.Layer(0).TargetChecksum
		owner := p.closeState.wiredStore.Load()
		if owner != nil && owner.isPackInstanceActive(p, targetSum) {
			res.Family.BindInventoryReader(owner, func() bool {
				return owner.isPackInstanceActive(p, targetSum)
			})
		}
	}
	if p.tree != nil {
		res, err := openPackBitmapInTree(ctx, p.tree, filepath.ToSlash(p.idxPath), bmHostPath, p.format, opts)
		if err == nil {
			bindOwnerIfActive(res)
		}
		return res, err
	}

	dir := filepath.Dir(p.idxPath)
	idxBase := filepath.Base(p.idxPath)

	osTree, err := filetree.OpenOS(dir, filetree.OSOptions{CreateRoot: false})
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return BitmapOpenResult{Absent: true, Path: bmHostPath}, nil
		}
		return BitmapOpenResult{}, translatePackTreeErr(dir, err)
	}
	defer func() { _ = osTree.Close() }()

	res, err := openPackBitmapInTree(ctx, osTree, idxBase, bmHostPath, p.format, opts)
	if err == nil {
		bindOwnerIfActive(res)
	}
	return res, err
}

// OpenPackBitmap opens and validates "<stem>.bitmap" in s's pack directory
// without mutating any stored file.
func (s *Store) OpenPackBitmap(ctx context.Context, stem string, opts BitmapOpenOptions) (BitmapOpenResult, error) {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	if err := s.checkClosed(); err != nil {
		return BitmapOpenResult{}, err
	}
	cleanStem, err := validatePackStemPath(stem)
	if err != nil {
		return BitmapOpenResult{}, err
	}
	bindIfLiveInStore := func(res BitmapOpenResult) {
		if res.Family == nil || res.Space == nil || res.Space.NumLayers() != 1 {
			return
		}
		targetSum := res.Space.Layer(0).TargetChecksum
		var matched *Packfile
		s.mu.RLock()
		if !s.closed {
			for _, pf := range s.packs {
				if pf != nil && pf.name == cleanStem && !pf.isClosing() && pf.PackChecksum() == targetSum {
					matched = pf
					break
				}
			}
		}
		s.mu.RUnlock()
		if matched != nil {
			res.Family.BindInventoryReader(s, func() bool {
				return s.isPackInstanceActive(matched, targetSum)
			})
		}
	}
	if s != nil && s.tree != nil && s.packDir == "" {
		res, err := OpenPackBitmapTree(ctx, s.tree, cleanStem+".idx", s.format, opts)
		if err == nil {
			bindIfLiveInStore(res)
		}
		return res, err
	}
	if s == nil || s.packDir == "" {
		return BitmapOpenResult{}, &object.CapabilityUnavailableError{
			Capability: "pack-directory",
			Subject:    "objpack.Store.OpenPackBitmap",
		}
	}
	if !opts.Damage.Valid() {
		return BitmapOpenResult{}, &bitmap.InvalidOptionsError{
			Option: "Damage",
			Value:  fmt.Sprintf("%d", opts.Damage),
			Reason: "unknown bitmap damage policy",
		}
	}
	if !s.format.Valid() {
		return BitmapOpenResult{}, &object.InvalidIDError{Format: s.format}
	}
	if err := ctx.Err(); err != nil {
		return BitmapOpenResult{}, err
	}

	bmHostPath := filepath.Join(s.packDir, cleanStem+".bitmap")
	osTree, err := filetree.OpenOS(s.packDir, filetree.OSOptions{
		Perm:       s.sharedPerm,
		CreateRoot: false,
	})
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return BitmapOpenResult{Absent: true, Path: bmHostPath}, nil
		}
		return BitmapOpenResult{}, translatePackTreeErr(s.packDir, err)
	}
	defer func() { _ = osTree.Close() }()

	res, err := openPackBitmapInTree(ctx, osTree, cleanStem+".idx", bmHostPath, s.format, opts)
	if err == nil {
		bindIfLiveInStore(res)
	}
	return res, err
}

// OpenPackBitmapTree opens and validates the .bitmap sidecar sharing idxPath's
// stem inside tree without mutating any stored file.
func OpenPackBitmapTree(
	ctx context.Context,
	tree filetree.Reader,
	idxPath string,
	format object.Format,
	opts BitmapOpenOptions,
) (BitmapOpenResult, error) {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	parts, err := filetree.ValidatePath(idxPath, false)
	if err != nil {
		return BitmapOpenResult{}, err
	}
	if tree == nil {
		return BitmapOpenResult{}, &object.CapabilityUnavailableError{
			Capability: "filetree.Reader",
			Subject:    "objpack.OpenPackBitmapTree",
		}
	}
	if !opts.Damage.Valid() {
		return BitmapOpenResult{}, &bitmap.InvalidOptionsError{
			Option: "Damage",
			Value:  fmt.Sprintf("%d", opts.Damage),
			Reason: "unknown bitmap damage policy",
		}
	}
	base := parts[len(parts)-1]
	if !strings.HasSuffix(base, ".idx") || len(base) <= len(".idx") {
		return BitmapOpenResult{}, &bitmap.InvalidOptionsError{
			Option: "IndexPath",
			Value:  idxPath,
			Reason: "pack index path must end in .idx",
		}
	}
	if !format.Valid() {
		return BitmapOpenResult{}, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return BitmapOpenResult{}, err
	}

	bmPath := strings.TrimSuffix(idxPath, ".idx") + ".bitmap"
	return openPackBitmapInTree(ctx, tree, idxPath, bmPath, format, opts)
}

func openPackBitmapInTree(
	ctx context.Context,
	tree filetree.Reader,
	idxRelPath string,
	reportedBMPath string,
	format object.Format,
	opts BitmapOpenOptions,
) (BitmapOpenResult, error) {
	stemRel := strings.TrimSuffix(idxRelPath, ".idx")
	bmRelPath := stemRel + ".bitmap"
	revRelPath := stemRel + ".rev"

	onDamage := func(loc string, err error) (BitmapOpenResult, error) {
		if opts.Damage == bitmap.DamageFallback {
			return BitmapOpenResult{
				Ignored: true,
				Path:    reportedBMPath,
			}, nil
		}
		return BitmapOpenResult{}, toPackCorruptError(loc, err)
	}

	var (
		bmBytes  []byte
		idxBytes []byte
		revBytes []byte
		synced   bool
	)
	for range maxConsistentBitmapReads {
		if err := ctx.Err(); err != nil {
			return BitmapOpenResult{}, err
		}
		bData, bInfo, bPresent, bErr := readConsistentPackTreeFile(ctx, tree, bmRelPath, reportedBMPath)
		if bErr != nil {
			return BitmapOpenResult{}, bErr
		}
		if !bPresent {
			return BitmapOpenResult{
				Absent: true,
				Path:   reportedBMPath,
			}, nil
		}

		iData, iInfo, iPresent, iErr := readConsistentPackTreeFile(ctx, tree, idxRelPath, reportedBMPath)
		if iErr != nil {
			return BitmapOpenResult{}, iErr
		}
		if !iPresent {
			return onDamage(reportedBMPath, errors.New("associated pack index file does not exist"))
		}

		var rData []byte
		if opts.ReadReverseIndex {
			rd, _, rPresent, rErr := readConsistentPackTreeFile(ctx, tree, revRelPath, reportedBMPath)
			if rErr != nil {
				return BitmapOpenResult{}, rErr
			}
			if rPresent {
				rData = rd
			}
		}

		bAfter, bStatErr := tree.Lstat(ctx, bmRelPath)
		if bStatErr != nil {
			if errors.Is(bStatErr, filetree.ErrNoEntry) {
				continue
			}
			return BitmapOpenResult{}, translatePackTreeErr(reportedBMPath, bStatErr)
		}
		iAfter, iStatErr := tree.Lstat(ctx, idxRelPath)
		if iStatErr != nil {
			if errors.Is(iStatErr, filetree.ErrNoEntry) {
				continue
			}
			return BitmapOpenResult{}, translatePackTreeErr(reportedBMPath, iStatErr)
		}
		if samePackTreeSnapshot(bInfo, bAfter, len(bData)) && samePackTreeSnapshot(iInfo, iAfter, len(iData)) {
			bmBytes = bData
			idxBytes = iData
			revBytes = rData
			synced = true
			break
		}
	}
	if !synced {
		return BitmapOpenResult{}, &object.StorageFailureError{
			Location: reportedBMPath,
			Cause:    errors.New("pack or bitmap file concurrently replaced across bounded read attempts"),
		}
	}

	idx, err := pack.DecodeIndex(format, idxBytes)
	if err != nil {
		return onDamage(reportedBMPath, err)
	}
	space, err := bitmap.NewPackPositionSpaceWithReverse(idx, revBytes)
	if err != nil && len(revBytes) > 0 && opts.IgnoreCorruptRev {
		space, err = bitmap.NewPackPositionSpace(idx)
	}
	if err != nil {
		return onDamage(reportedBMPath, err)
	}

	file, err := bitmap.OpenFileAt(space, bmBytes, reportedBMPath)
	if err != nil {
		return onDamage(reportedBMPath, err)
	}
	fam, err := bitmap.NewFamily(space, file)
	if err != nil {
		return onDamage(reportedBMPath, err)
	}
	return BitmapOpenResult{
		Path:   reportedBMPath,
		Space:  space,
		File:   file,
		Family: fam,
	}, nil
}

// WritePackBitmap builds and atomically publishes "<stem>.bitmap" beside its
// durably installed pack and pack index in s's pack directory without creating
// a .bitmap.lock file.
func (s *Store) WritePackBitmap(
	ctx context.Context,
	source object.Reader,
	stem string,
	opts BitmapWriteOptions,
) (BitmapWriteResult, error) {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	if err := s.checkClosed(); err != nil {
		return BitmapWriteResult{}, err
	}
	cleanStem, err := validatePackStemPath(stem)
	if err != nil {
		return BitmapWriteResult{}, err
	}
	if s != nil && s.tree != nil && s.packDir == "" {
		return WritePackBitmapTree(ctx, source, s.tree, cleanStem+".idx", s.format, opts)
	}
	var storeFmt object.Format
	if s != nil {
		storeFmt = s.format
	}
	if err := preflightPackBitmapWrite(
		ctx,
		s != nil && s.packDir != "",
		"pack-directory",
		"objpack.Store.WritePackBitmap",
		source,
		cleanStem+".idx",
		storeFmt,
		opts,
	); err != nil {
		return BitmapWriteResult{}, err
	}

	osTree, err := filetree.OpenOS(s.packDir, filetree.OSOptions{
		Perm:       s.sharedPerm,
		CreateRoot: false,
	})
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return BitmapWriteResult{}, &bitmap.WritingRefusedError{
				Target: filepath.Join(s.packDir, cleanStem+".idx"),
				Reason: "pack directory does not exist",
			}
		}
		return BitmapWriteResult{}, translatePackTreeErr(s.packDir, err)
	}
	defer func() { _ = osTree.Close() }()

	hostBMPath := filepath.Join(s.packDir, cleanStem+".bitmap")
	hostIdxPath := filepath.Join(s.packDir, cleanStem+".idx")
	built, existedBefore, err := buildVerifiedPackBitmap(
		ctx,
		source,
		osTree,
		cleanStem+".idx",
		hostIdxPath,
		hostBMPath,
		s.format,
		opts,
	)
	if err != nil {
		return BitmapWriteResult{}, err
	}

	if err := s.publishBitmapOS(ctx, hostBMPath, built.Bytes, opts.afterRename, opts.syncDir); err != nil {
		return BitmapWriteResult{}, err
	}
	return makePackBitmapWriteResult(hostBMPath, built, existedBefore), nil
}

// WritePackBitmapTree builds and atomically publishes the .bitmap sidecar
// sharing idxPath's stem inside tree without creating a .bitmap.lock file.
func WritePackBitmapTree(
	ctx context.Context,
	source object.Reader,
	tree filetree.Tree,
	idxPath string,
	format object.Format,
	opts BitmapWriteOptions,
) (BitmapWriteResult, error) {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	if _, err := filetree.ValidatePath(idxPath, false); err != nil {
		return BitmapWriteResult{}, err
	}
	if err := preflightPackBitmapWrite(
		ctx,
		tree != nil,
		"filetree.Tree",
		"objpack.WritePackBitmapTree",
		source,
		idxPath,
		format,
		opts,
	); err != nil {
		return BitmapWriteResult{}, err
	}

	bmPath := strings.TrimSuffix(idxPath, ".idx") + ".bitmap"
	built, existedBefore, err := buildVerifiedPackBitmap(
		ctx,
		source,
		tree,
		idxPath,
		idxPath,
		bmPath,
		format,
		opts,
	)
	if err != nil {
		return BitmapWriteResult{}, err
	}

	if err := publishBitmapInTree(ctx, tree, bmPath, built.Bytes, opts.afterRename, opts.syncDir); err != nil {
		return BitmapWriteResult{}, err
	}
	return makePackBitmapWriteResult(bmPath, built, existedBefore), nil
}

func buildVerifiedPackBitmap(
	ctx context.Context,
	source object.Reader,
	tree filetree.Reader,
	idxRelPath string,
	reportedIdxPath string,
	reportedBMPath string,
	format object.Format,
	opts BitmapWriteOptions,
) (bitmap.BuildResult, bool, error) {
	stemRel := strings.TrimSuffix(idxRelPath, ".idx")
	packRelPath := stemRel + ".pack"
	revRelPath := stemRel + ".rev"
	bmRelPath := stemRel + ".bitmap"

	idxBytes, idxInfo, idxPresent, err := readConsistentPackTreeFile(ctx, tree, idxRelPath, reportedIdxPath)
	if err != nil {
		return bitmap.BuildResult{}, false, err
	}
	if !idxPresent {
		return bitmap.BuildResult{}, false, &bitmap.WritingRefusedError{
			Target: reportedIdxPath,
			Reason: "target pack index is not installed",
		}
	}
	idx, err := pack.DecodeIndex(format, idxBytes)
	if err != nil {
		return bitmap.BuildResult{}, false, toPackCorruptError(reportedIdxPath, err)
	}

	packInfo, err := verifyInstalledPackMatchesIndex(ctx, tree, packRelPath, strings.TrimSuffix(reportedIdxPath, ".idx")+".pack", format, idx)
	if err != nil {
		return bitmap.BuildResult{}, false, err
	}

	var revBytes []byte
	if opts.ReadReverseIndex {
		rd, _, rPresent, rErr := readConsistentPackTreeFile(ctx, tree, revRelPath, strings.TrimSuffix(reportedIdxPath, ".idx")+".rev")
		if rErr != nil {
			return bitmap.BuildResult{}, false, rErr
		}
		if rPresent {
			revBytes = rd
		}
	}

	space, err := bitmap.NewPackPositionSpaceWithReverse(idx, revBytes)
	if err != nil && len(revBytes) > 0 && opts.IgnoreCorruptRev {
		space, err = bitmap.NewPackPositionSpace(idx)
	}
	if err != nil {
		return bitmap.BuildResult{}, false, err
	}

	buildOpts := opts.Build
	if buildOpts.Location == "" {
		buildOpts.Location = reportedBMPath
	}
	if buildOpts.Selection == bitmap.SelectWindowed && len(buildOpts.Candidates) == 0 && opts.ScanTargetCommits {
		cands, cErr := bitmap.CollectTargetCandidates(ctx, source, space, buildOpts.PreferredCommits)
		if cErr != nil {
			return bitmap.BuildResult{}, false, cErr
		}
		buildOpts.Candidates = cands
	}

	built, err := bitmap.Build(ctx, source, space, buildOpts)
	if err != nil {
		return bitmap.BuildResult{}, false, err
	}

	// Re-verify that the target.idx and.pack remain installed and unchanged before
	// publishing.bitmap.
	curIdxInfo, err := tree.Lstat(ctx, idxRelPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return bitmap.BuildResult{}, false, &bitmap.WritingRefusedError{
				Target: reportedIdxPath,
				Reason: "target pack index was removed before bitmap publication",
			}
		}
		return bitmap.BuildResult{}, false, translatePackTreeErr(reportedIdxPath, err)
	}
	curPackInfo, err := tree.Lstat(ctx, packRelPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return bitmap.BuildResult{}, false, &bitmap.WritingRefusedError{
				Target: strings.TrimSuffix(reportedIdxPath, ".idx") + ".pack",
				Reason: "target packfile was removed before bitmap publication",
			}
		}
		return bitmap.BuildResult{}, false, translatePackTreeErr(strings.TrimSuffix(reportedIdxPath, ".idx")+".pack", err)
	}
	if !samePackTreeMetadata(idxInfo, curIdxInfo) || !samePackTreeMetadata(packInfo, curPackInfo) {
		return bitmap.BuildResult{}, false, &bitmap.WritingRefusedError{
			Target: reportedIdxPath,
			Reason: "target pack or pack index was concurrently replaced before bitmap publication",
		}
	}

	var existedBefore bool
	if _, stErr := tree.Lstat(ctx, bmRelPath); stErr == nil {
		existedBefore = true
	} else if !errors.Is(stErr, filetree.ErrNoEntry) {
		return bitmap.BuildResult{}, false, translatePackTreeErr(reportedBMPath, stErr)
	}

	return built, existedBefore, nil
}

func (s *Store) publishBitmapOS(
	ctx context.Context,
	hostBMPath string,
	payload []byte,
	afterRename func(),
	customSyncDir func(string) error,
) error {
	dir := filepath.Dir(hostBMPath)
	tmp, err := lockfile.CreateTemp(ctx, dir, "bitmap", lockfile.TempOptions{
		Perm:          s.sharedPerm,
		BaseMode:      0o444,
		ReadOnlyFinal: true,
		CreateParents: false,
		NoSyncDir:     true,
	})
	if err != nil {
		return mapPackLockfileErr(hostBMPath, err)
	}
	defer func() { _ = tmp.Close() }()

	if _, err := tmp.Write(payload); err != nil {
		cErr := tmp.Cleanup()
		if cErr != nil {
			return &object.StorageFailureError{
				Location:   tmp.Path(),
				Cause:      mapPackLockfileErr(tmp.Path(), cErr),
				PriorCause: mapPackLockfileErr(tmp.Path(), err),
			}
		}
		return mapPackLockfileErr(tmp.Path(), err)
	}

	if err := tmp.Publish(ctx, hostBMPath); err != nil {
		return mapPackLockfileErr(hostBMPath, err)
	}

	// Atomic rename has completed: complete directory durability and bookkeeping
	// even if ctx is cancelled now.
	if afterRename != nil {
		afterRename()
	}
	syncFn := fsio.SyncDir
	if customSyncDir != nil {
		syncFn = customSyncDir
	}
	if syncErr := syncFn(dir); syncErr != nil {
		return &object.OutcomeUnknownError{
			Subject:         hostBMPath,
			RenameCompleted: true,
			Cause:           syncErr,
		}
	}
	return nil
}

func publishBitmapInTree(
	ctx context.Context,
	tree filetree.Tree,
	bmRelPath string,
	payload []byte,
	afterRename func(),
	customSyncDir func(string) error,
) error {
	err := tree.PublishFile(ctx, bmRelPath, payload, filetree.WriteOptions{
		ReadOnly:      true,
		CreateParents: false,
	})
	if err != nil {
		return translatePackTreeErr(bmRelPath, err)
	}

	if afterRename != nil {
		afterRename()
	}
	if customSyncDir != nil {
		parentRel := path.Dir(bmRelPath)
		if parentRel == "." {
			parentRel = ""
		}
		if syncErr := customSyncDir(parentRel); syncErr != nil {
			return &object.OutcomeUnknownError{
				Subject:         bmRelPath,
				RenameCompleted: true,
				Cause:           syncErr,
			}
		}
	}
	return nil
}

func makePackBitmapWriteResult(pathStr string, built bitmap.BuildResult, existedBefore bool) BitmapWriteResult {
	var summary BitmapUpdateSummary
	if existedBefore {
		summary.Rewritten = []string{pathStr}
	} else {
		summary.Written = []string{pathStr}
	}
	return BitmapWriteResult{
		Path:             pathStr,
		Checksum:         built.Checksum,
		TargetChecksum:   built.TargetChecksum,
		File:             built.File,
		Family:           built.Family,
		SelectedCommits:  built.SelectedCommits,
		PseudoMergeCount: built.PseudoMergeCount,
		Summary:          summary,
	}
}

// VerifyBitmap runs read-only structural and optional object-closure
// verification on p's .bitmap sidecar, returning inconsistencies as data.
func (p *Packfile) VerifyBitmap(
	ctx context.Context,
	source object.Reader,
	opts BitmapVerifyOptions,
) (bitmap.VerifyReport, error) {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	if p != nil && strings.ContainsRune(p.idxPath, '\x00') {
		return bitmap.VerifyReport{}, &filetree.OutsideRootError{
			Path:   p.idxPath,
			Reason: "invalid host path",
		}
	}
	if p == nil || p.idx == nil || p.idxPath == "" {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "objpack.Packfile",
			Subject:    "objpack.Packfile.VerifyBitmap",
		}
	}
	if opts.VerifyAgainstObjects && source == nil {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "objpack.Packfile.VerifyBitmap",
		}
	}
	if !p.format.Valid() {
		return bitmap.VerifyReport{}, &object.InvalidIDError{Format: p.format}
	}
	if err := checkReaderMatchesFormat(p.format, source); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if err := ctx.Err(); err != nil {
		return bitmap.VerifyReport{}, err
	}

	bmHostPath := p.bitmapPath
	if bmHostPath == "" {
		bmHostPath = strings.TrimSuffix(p.idxPath, ".idx") + ".bitmap"
	}
	if p.tree != nil {
		return verifyPackBitmapInTree(ctx, p.tree, filepath.ToSlash(p.idxPath), bmHostPath, p.format, source, opts)
	}

	dir := filepath.Dir(p.idxPath)
	idxBase := filepath.Base(p.idxPath)

	osTree, err := filetree.OpenOS(dir, filetree.OSOptions{CreateRoot: false})
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return bitmap.VerifyReport{Absent: true}, nil
		}
		return bitmap.VerifyReport{}, translatePackTreeErr(dir, err)
	}
	defer func() { _ = osTree.Close() }()

	return verifyPackBitmapInTree(ctx, osTree, idxBase, bmHostPath, p.format, source, opts)
}

// VerifyPackBitmap runs read-only structural and optional object-closure
// verification on "<stem>.bitmap" in s's pack directory, returning findings as
// data without modifying any file.
func (s *Store) VerifyPackBitmap(
	ctx context.Context,
	stem string,
	source object.Reader,
	opts BitmapVerifyOptions,
) (bitmap.VerifyReport, error) {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	if err := s.checkClosed(); err != nil {
		return bitmap.VerifyReport{}, err
	}
	cleanStem, err := validatePackStemPath(stem)
	if err != nil {
		return bitmap.VerifyReport{}, err
	}
	if s != nil && s.tree != nil && s.packDir == "" {
		return VerifyPackBitmapTree(ctx, s.tree, cleanStem+".idx", s.format, source, opts)
	}
	if s == nil || s.packDir == "" {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "pack-directory",
			Subject:    "objpack.Store.VerifyPackBitmap",
		}
	}
	if opts.VerifyAgainstObjects && source == nil {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "objpack.Store.VerifyPackBitmap",
		}
	}
	if !s.format.Valid() {
		return bitmap.VerifyReport{}, &object.InvalidIDError{Format: s.format}
	}
	if err := checkReaderMatchesFormat(s.format, source); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if err := ctx.Err(); err != nil {
		return bitmap.VerifyReport{}, err
	}

	bmHostPath := filepath.Join(s.packDir, cleanStem+".bitmap")
	osTree, err := filetree.OpenOS(s.packDir, filetree.OSOptions{
		Perm:       s.sharedPerm,
		CreateRoot: false,
	})
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return bitmap.VerifyReport{Absent: true}, nil
		}
		return bitmap.VerifyReport{}, translatePackTreeErr(s.packDir, err)
	}
	defer func() { _ = osTree.Close() }()

	return verifyPackBitmapInTree(ctx, osTree, cleanStem+".idx", bmHostPath, s.format, source, opts)
}

// VerifyAllBitmaps runs read-only structural and optional object-closure
// verification across every pack stem in s's pack directory without requiring
// unaffected sibling `.idx` or `.pack` files to open cleanly.
func (s *Store) VerifyAllBitmaps(
	ctx context.Context,
	source object.Reader,
	opts BitmapVerifyOptions,
) (bitmap.VerifyReport, error) {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	if err := s.checkClosed(); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if s == nil || (s.packDir == "" && s.tree == nil) {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "pack-directory",
			Subject:    "objpack.Store.VerifyAllBitmaps",
		}
	}
	if opts.VerifyAgainstObjects && source == nil {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "objpack.Store.VerifyAllBitmaps",
		}
	}
	if !s.format.Valid() {
		return bitmap.VerifyReport{}, &object.InvalidIDError{Format: s.format}
	}
	if err := checkReaderMatchesFormat(s.format, source); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if err := ctx.Err(); err != nil {
		return bitmap.VerifyReport{}, err
	}

	var scanTree filetree.Reader = s.tree
	if scanTree == nil {
		osTree, err := filetree.OpenOS(s.packDir, filetree.OSOptions{
			Perm:       s.sharedPerm,
			CreateRoot: false,
		})
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
				return bitmap.VerifyReport{Absent: true}, nil
			}
			return bitmap.VerifyReport{}, translatePackTreeErr(s.packDir, err)
		}
		defer func() { _ = osTree.Close() }()
		scanTree = osTree
	}

	entries, err := scanTree.ReadDir(ctx, "")
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return bitmap.VerifyReport{Absent: true}, nil
		}
		return bitmap.VerifyReport{}, translatePackTreeErr(s.packDir, err)
	}
	stems := make(map[string]bool)
	for _, ent := range entries {
		if ent.Kind == filetree.KindRegular {
			if stem, _, _, ok := ParsePackFilename(s.format, ent.Name); ok {
				stems[stem] = true
			}
		}
	}
	sortedStems := make([]string, 0, len(stems))
	for stem := range stems {
		sortedStems = append(sortedStems, stem)
	}
	slices.Sort(sortedStems)

	var examined []string
	var findings []bitmap.Finding
	for _, stem := range sortedStems {
		if err := ctx.Err(); err != nil {
			return bitmap.VerifyReport{}, err
		}
		bmHostPath := stem + ".bitmap"
		if s.packDir != "" {
			bmHostPath = filepath.Join(s.packDir, bmHostPath)
		}
		rep, vErr := verifyPackBitmapInTree(ctx, scanTree, stem+".idx", bmHostPath, s.format, source, opts)
		if vErr != nil {
			return bitmap.VerifyReport{}, vErr
		}
		if !rep.Absent {
			examined = append(examined, rep.ExaminedFiles...)
			findings = append(findings, rep.Findings...)
		}
	}
	return bitmap.VerifyReport{
		Absent:        len(examined) == 0 && len(findings) == 0,
		ExaminedFiles: examined,
		Findings:      findings,
	}, nil
}

// VerifyPackBitmapTree runs read-only structural and optional object-closure
// verification on the .bitmap sidecar sharing idxPath's stem inside tree.
func VerifyPackBitmapTree(
	ctx context.Context,
	tree filetree.Reader,
	idxPath string,
	format object.Format,
	source object.Reader,
	opts BitmapVerifyOptions,
) (bitmap.VerifyReport, error) {
	if ctx == nil {
		panic("objpack: nil context.Context is misuse")
	}
	parts, err := filetree.ValidatePath(idxPath, false)
	if err != nil {
		return bitmap.VerifyReport{}, err
	}
	if tree == nil {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "filetree.Reader",
			Subject:    "objpack.VerifyPackBitmapTree",
		}
	}
	if opts.VerifyAgainstObjects && source == nil {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "objpack.VerifyPackBitmapTree",
		}
	}
	base := parts[len(parts)-1]
	if !strings.HasSuffix(base, ".idx") || len(base) <= len(".idx") {
		return bitmap.VerifyReport{}, &bitmap.InvalidOptionsError{
			Option: "IndexPath",
			Value:  idxPath,
			Reason: "pack index path must end in .idx",
		}
	}
	if !format.Valid() {
		return bitmap.VerifyReport{}, &object.InvalidIDError{Format: format}
	}
	if err := checkReaderMatchesFormat(format, source); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if err := ctx.Err(); err != nil {
		return bitmap.VerifyReport{}, err
	}

	bmPath := strings.TrimSuffix(idxPath, ".idx") + ".bitmap"
	return verifyPackBitmapInTree(ctx, tree, idxPath, bmPath, format, source, opts)
}

func verifyPackBitmapInTree(
	ctx context.Context,
	tree filetree.Reader,
	idxRelPath string,
	reportedBMPath string,
	format object.Format,
	source object.Reader,
	opts BitmapVerifyOptions,
) (bitmap.VerifyReport, error) {
	stemRel := strings.TrimSuffix(idxRelPath, ".idx")
	bmRelPath := stemRel + ".bitmap"
	revRelPath := stemRel + ".rev"

	var (
		bmBytes    []byte
		idxBytes   []byte
		idxPresent bool
		revBytes   []byte
		synced     bool
	)
	for range maxConsistentBitmapReads {
		if err := ctx.Err(); err != nil {
			return bitmap.VerifyReport{}, err
		}
		bData, bInfo, bPresent, bErr := readConsistentPackTreeFile(ctx, tree, bmRelPath, reportedBMPath)
		if bErr != nil {
			return bitmap.VerifyReport{}, bErr
		}
		if !bPresent {
			return bitmap.VerifyReport{Absent: true}, nil
		}

		iData, iInfo, iPres, iErr := readConsistentPackTreeFile(ctx, tree, idxRelPath, reportedBMPath)
		if iErr != nil {
			return bitmap.VerifyReport{}, iErr
		}

		var rData []byte
		if iPres && opts.ReadReverseIndex {
			rd, _, rPres, rErr := readConsistentPackTreeFile(ctx, tree, revRelPath, reportedBMPath)
			if rErr != nil {
				return bitmap.VerifyReport{}, rErr
			}
			if rPres {
				rData = rd
			}
		}

		bAfter, bStatErr := tree.Lstat(ctx, bmRelPath)
		if bStatErr != nil {
			if errors.Is(bStatErr, filetree.ErrNoEntry) {
				continue
			}
			return bitmap.VerifyReport{}, translatePackTreeErr(reportedBMPath, bStatErr)
		}
		if iPres {
			iAfter, iStatErr := tree.Lstat(ctx, idxRelPath)
			if iStatErr != nil {
				if errors.Is(iStatErr, filetree.ErrNoEntry) {
					continue
				}
				return bitmap.VerifyReport{}, translatePackTreeErr(reportedBMPath, iStatErr)
			}
			if !samePackTreeSnapshot(iInfo, iAfter, len(iData)) {
				continue
			}
		}
		if samePackTreeSnapshot(bInfo, bAfter, len(bData)) {
			bmBytes = bData
			idxBytes = iData
			idxPresent = iPres
			revBytes = rData
			synced = true
			break
		}
	}
	if !synced {
		return bitmap.VerifyReport{}, &object.StorageFailureError{
			Location: reportedBMPath,
			Cause:    errors.New("pack or bitmap file concurrently replaced across bounded read attempts"),
		}
	}

	reportUnassociated := func(reason string) bitmap.VerifyReport {
		insp := bitmap.InspectBytes(format, bmBytes, nil)
		findings := make([]bitmap.Finding, 0, len(insp.Diagnostics)+1)
		for _, fd := range insp.Diagnostics {
			fd.Location = reportedBMPath
			findings = append(findings, fd)
		}
		findings = append(findings, bitmap.Finding{
			Kind:       bitmap.FindingAssociationMismatch,
			Location:   reportedBMPath,
			EntryIndex: -1,
			Detail:     reason,
		})
		return bitmap.VerifyReport{
			ExaminedFiles: []string{reportedBMPath},
			Findings:      findings,
		}
	}

	if !idxPresent {
		return reportUnassociated("associated pack index file does not exist"), nil
	}
	idx, err := pack.DecodeIndex(format, idxBytes)
	if err != nil {
		return reportUnassociated("associated pack index is unreadable: " + err.Error()), nil
	}
	space, err := bitmap.NewPackPositionSpaceWithReverse(idx, revBytes)
	if err != nil && len(revBytes) > 0 && opts.IgnoreCorruptRev {
		space, err = bitmap.NewPackPositionSpace(idx)
	}
	if err != nil {
		return reportUnassociated("associated pack position space is invalid: " + err.Error()), nil
	}

	if opts.VerifyAgainstObjects {
		return bitmap.VerifyBytesAgainstObjects(ctx, space, bmBytes, reportedBMPath, source)
	}
	return bitmap.VerifyBytes(space, bmBytes, reportedBMPath)
}

// --- Preflight, Pack-Verification, and Filetree Helpers ---

func validatePackStemPath(stem string) (string, error) {
	if stem == "" || stem == "." || stem == ".." || strings.ContainsAny(stem, "/\\\x00") {
		return "", &filetree.OutsideRootError{
			Path:   stem,
			Reason: "pack stem must be a single path segment",
		}
	}
	trimmed := pack.TrimStem(stem)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return "", &filetree.OutsideRootError{
			Path:   stem,
			Reason: "invalid pack stem",
		}
	}
	return trimmed, nil
}

func checkReaderMatchesFormat(format object.Format, r object.Reader) error {
	if r == nil {
		return nil
	}
	if f, ok := object.UnwrapAs[object.Formatter](r); ok {
		rf := f.Format()
		if rf != object.FormatUnset && !rf.Valid() {
			return &object.InvalidIDError{Format: rf}
		}
		if rf.Valid() && rf != format {
			return &object.FormatMismatchError{
				Expected: format,
				Actual:   rf,
			}
		}
	}
	return nil
}

func preflightPackBitmapWrite(
	ctx context.Context,
	hasTargetCap bool,
	targetCapName string,
	subject string,
	source object.Reader,
	idxPath string,
	format object.Format,
	opts BitmapWriteOptions,
) error {
	if !hasTargetCap {
		return &object.CapabilityUnavailableError{
			Capability: targetCapName,
			Subject:    subject,
		}
	}
	err := bitmap.PreflightWriteOptions(ctx, subject, source, format, opts.Build)
	if errors.Is(err, object.ErrCapabilityUnavailable) {
		return err
	}
	base := path.Base(idxPath)
	if !strings.HasSuffix(base, ".idx") || len(base) <= len(".idx") {
		return &bitmap.InvalidOptionsError{
			Option: "IndexPath",
			Value:  idxPath,
			Reason: "pack index path must end in .idx",
		}
	}
	return err
}

func verifyInstalledPackMatchesIndex(
	ctx context.Context,
	tree filetree.Reader,
	packRelPath string,
	reportedPackPath string,
	format object.Format,
	idx *pack.Index,
) (filetree.EntryInfo, error) {
	rawSize := uint64(format.RawSize())
	minPackSize := 12 + rawSize

	for range maxConsistentBitmapReads {
		if err := ctx.Err(); err != nil {
			return filetree.EntryInfo{}, err
		}
		infoBefore, err := tree.Lstat(ctx, packRelPath)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				return filetree.EntryInfo{}, &bitmap.WritingRefusedError{
					Target: reportedPackPath,
					Reason: "target packfile is not installed",
				}
			}
			return filetree.EntryInfo{}, translatePackTreeErr(reportedPackPath, err)
		}
		if infoBefore.Kind != filetree.KindRegular {
			return filetree.EntryInfo{}, &object.StorageFailureError{
				Location: reportedPackPath,
				Cause:    fmt.Errorf("pack path %q has non-regular kind %s", reportedPackPath, infoBefore.Kind),
			}
		}
		if infoBefore.Size < minPackSize {
			return filetree.EntryInfo{}, &object.CorruptError{
				Location: reportedPackPath,
				Detail:   "packfile shorter than header and trailer",
			}
		}

		rc, oErr := tree.Open(ctx, packRelPath)
		if oErr != nil {
			if errors.Is(oErr, filetree.ErrNoEntry) {
				continue
			}
			return filetree.EntryInfo{}, translatePackTreeErr(reportedPackPath, oErr)
		}

		var hdr [12]byte
		trailer := make([]byte, rawSize)
		trailerOff := infoBefore.Size - rawSize
		var readErr error

		if ra, ok := rc.(io.ReaderAt); ok {
			_, readErr = ra.ReadAt(hdr[:], 0)
			if readErr == nil || errors.Is(readErr, io.EOF) {
				var nTr int
				nTr, readErr = ra.ReadAt(trailer, int64(trailerOff))
				if nTr == int(rawSize) && errors.Is(readErr, io.EOF) {
					readErr = nil
				} else if readErr == nil && nTr < int(rawSize) {
					readErr = io.ErrUnexpectedEOF
				}
			}
		} else {
			if _, readErr = io.ReadFull(rc, hdr[:]); readErr == nil {
				skip := int64(trailerOff) - 12
				if skip > 0 {
					_, readErr = io.CopyN(io.Discard, rc, skip)
				}
				if readErr == nil {
					_, readErr = io.ReadFull(rc, trailer)
				}
			}
		}
		_ = rc.Close()

		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				return filetree.EntryInfo{}, &object.CorruptError{
					Location: reportedPackPath,
					Detail:   "truncated packfile stream",
				}
			}
			return filetree.EntryInfo{}, translatePackTreeErr(reportedPackPath, readErr)
		}

		infoAfter, aErr := tree.Lstat(ctx, packRelPath)
		if aErr != nil {
			if errors.Is(aErr, filetree.ErrNoEntry) {
				continue
			}
			return filetree.EntryInfo{}, translatePackTreeErr(reportedPackPath, aErr)
		}
		if !samePackTreeMetadata(infoBefore, infoAfter) {
			continue
		}

		_, numEntries, hErr := pack.DecodeHeader(hdr[:])
		if hErr != nil {
			return filetree.EntryInfo{}, toPackCorruptError(reportedPackPath, hErr)
		}
		if int(numEntries) != idx.Count() {
			return filetree.EntryInfo{}, &object.CorruptError{
				Location: reportedPackPath,
				Detail:   fmt.Sprintf("pack header entry count %d does not match index entry count %d", numEntries, idx.Count()),
			}
		}
		trailerID, idErr := object.IDFromRawBytes(format, trailer)
		if idErr != nil || trailerID != idx.PackChecksum {
			return filetree.EntryInfo{}, &object.CorruptError{
				Location: reportedPackPath,
				Detail:   "pack trailer checksum does not match index pack checksum",
			}
		}
		for i := range idx.Count() {
			e := idx.Entry(i)
			if e.Offset < 12 || e.Offset >= trailerOff {
				return filetree.EntryInfo{}, &object.CorruptError{
					Location: reportedPackPath,
					Detail:   "index entry offset out of pack data bounds",
				}
			}
		}
		return infoAfter, nil
	}

	return filetree.EntryInfo{}, &object.StorageFailureError{
		Location: reportedPackPath,
		Cause:    errors.New("packfile concurrently replaced across bounded read attempts"),
	}
}

func readConsistentPackTreeFile(
	ctx context.Context,
	r filetree.Reader,
	relPath string,
	reportedLoc string,
) ([]byte, filetree.EntryInfo, bool, error) {
	for range maxConsistentBitmapReads {
		if err := ctx.Err(); err != nil {
			return nil, filetree.EntryInfo{}, false, err
		}
		infoBefore, err := r.Lstat(ctx, relPath)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				return nil, filetree.EntryInfo{}, false, nil
			}
			return nil, filetree.EntryInfo{}, false, translatePackTreeErr(reportedLoc, err)
		}
		if infoBefore.Kind != filetree.KindRegular {
			return nil, filetree.EntryInfo{}, false, &object.StorageFailureError{
				Location: reportedLoc,
				Cause:    fmt.Errorf("path %q has non-regular kind %s", relPath, infoBefore.Kind),
			}
		}
		data, err := r.ReadFile(ctx, relPath)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				continue
			}
			return nil, filetree.EntryInfo{}, false, translatePackTreeErr(reportedLoc, err)
		}
		infoAfter, err := r.Lstat(ctx, relPath)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				continue
			}
			return nil, filetree.EntryInfo{}, false, translatePackTreeErr(reportedLoc, err)
		}
		if samePackTreeSnapshot(infoBefore, infoAfter, len(data)) {
			return data, infoAfter, true, nil
		}
	}
	return nil, filetree.EntryInfo{}, false, &object.StorageFailureError{
		Location: reportedLoc,
		Cause:    errors.New("file concurrently replaced across bounded read attempts"),
	}
}

func samePackTreeMetadata(a, b filetree.EntryInfo) bool {
	if a.Kind != b.Kind || a.Size != b.Size {
		return false
	}
	if a.HasIdentity != b.HasIdentity {
		return false
	}
	if a.HasIdentity && !filetree.SameFile(a, b) {
		return false
	}
	if a.HasModTime && b.HasModTime && !a.ModTime.Equal(b.ModTime) {
		return false
	}
	if a.HasChangeTime && b.HasChangeTime && !a.ChangeTime.Equal(b.ChangeTime) {
		return false
	}
	return true
}

func samePackTreeSnapshot(before, after filetree.EntryInfo, readLen int) bool {
	if after.Kind != filetree.KindRegular {
		return false
	}
	if before.Size != after.Size || before.Size != uint64(readLen) {
		return false
	}
	return samePackTreeMetadata(before, after)
}

func toPackCorruptError(location string, err error) *object.CorruptError {
	var ce *object.CorruptError
	if errors.As(err, &ce) && ce != nil {
		cp := *ce
		if cp.Location == "" {
			cp.Location = location
		}
		return &cp
	}
	return &object.CorruptError{
		Location: location,
		Detail:   err.Error(),
	}
}

func translatePackTreeErr(location string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, object.ErrOutcomeUnknown) ||
		errors.Is(err, object.ErrStorageFailure) ||
		errors.Is(err, object.ErrLockHeld) ||
		errors.Is(err, object.ErrCorrupt) {
		return err
	}
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		return c.Cause
	case filetree.KindOutsideRoot:
		return err
	case filetree.KindLockHeld:
		return &object.LockHeldError{Lock: location}
	case filetree.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{
			Subject:         location,
			RenameCompleted: c.RenameCompleted,
			Cause:           cmp.Or(c.CombinedCause(), errors.New(err.Error())),
		}
	default:
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{
				Location:   location,
				Cause:      c.CleanupErr,
				PriorCause: c.PriorErr,
			}
		}
		return &object.StorageFailureError{
			Location: location,
			Cause:    cmp.Or(c.CombinedCause(), errors.New(err.Error())),
		}
	}
}
