package objmidx

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/revision/bitmap"
)

const maxConsistentMIDXBitmapReads = 8

var _ bitmap.Source = (*Store)(nil)

// MIDXBitmapFilename returns the "multi-pack-index-<checksum>.bitmap" filename
// for checksum.
func MIDXBitmapFilename(checksum object.ID) string {
	return "multi-pack-index-" + checksum.String() + ".bitmap"
}

// MIDXBitmapTreePath returns the confined tree path for a non-incremental
// ("<packDir>/multi-pack-index-<checksum>.bitmap") or incremental
// ("<packDir>/multi-pack-index.d/multi-pack-index-<checksum>.bitmap") MIDX
// bitmap sidecar.
func MIDXBitmapTreePath(packDir string, incremental bool, checksum object.ID) string {
	name := MIDXBitmapFilename(checksum)
	if incremental {
		return joinMIDXTreePath(joinMIDXTreePath(packDir, "multi-pack-index.d"), name)
	}
	return joinMIDXTreePath(packDir, name)
}

// BitmapOpenOptions configures MIDX .bitmap sidecar opening using plain scalar
// fields whose zero value selects [bitmap.DamageFallback].
type BitmapOpenOptions struct {
	Damage bitmap.DamagePolicy
}

// DefaultBitmapOpenOptions returns [BitmapOpenOptions] initialized with
// [bitmap.DamageFallback].
func DefaultBitmapOpenOptions() BitmapOpenOptions {
	return BitmapOpenOptions{
		Damage: bitmap.DamageFallback,
	}
}

// BitmapOpenResult reports the outcome of opening a single-file or
// incremental-chain MIDX bitmap family.
type BitmapOpenResult struct {
	Absent      bool
	Ignored     bool
	Incremental bool
	Paths       []string
	Space       *bitmap.PositionSpace
	Family      *bitmap.Family
}

// BitmapWriteOptions configures standalone MIDX .bitmap generation and atomic
// publication beside an existing active MIDX.
type BitmapWriteOptions struct {
	Build             bitmap.WriteOptions
	ScanTargetCommits bool

	afterRename func()
	syncDir     func(string) error
}

// DefaultBitmapWriteOptions returns [BitmapWriteOptions] initialized with
// [bitmap.DefaultWriteOptions] and ScanTargetCommits enabled.
func DefaultBitmapWriteOptions() BitmapWriteOptions {
	return BitmapWriteOptions{
		Build:             bitmap.DefaultWriteOptions(),
		ScanTargetCommits: true,
	}
}

// Validate checks that o holds valid bitmap build option values.
func (o BitmapWriteOptions) Validate() error {
	return bitmap.ValidateWriteOptions(o.Build)
}

// BitmapUpdateSummary records the file paths written, rewritten, superseded,
// and removed by a standalone MIDX .bitmap publication. Superseded MIDX bitmap
// files remain on disk for retirement alongside their associated MIDX files, so
// Removed is always empty.
type BitmapUpdateSummary struct {
	Written    []string
	Rewritten  []string
	Superseded []string
	Removed    []string
}

// BitmapWriteResult reports the outcome of publishing a .bitmap sidecar beside
// an existing active MIDX without modifying the MIDX bytes.
type BitmapWriteResult struct {
	Path             string
	Checksum         object.ID
	TargetChecksum   object.ID
	Incremental      bool
	File             *bitmap.File
	Family           *bitmap.Family
	SelectedCommits  []object.ID
	PseudoMergeCount uint32
	Summary          BitmapUpdateSummary
}

// BitmapVerifyOptions configures MIDX .bitmap verification.
type BitmapVerifyOptions struct {
	VerifyAgainstObjects bool
}

// DefaultBitmapVerifyOptions returns [BitmapVerifyOptions] with object-closure
// verification enabled.
func DefaultBitmapVerifyOptions() BitmapVerifyOptions {
	return BitmapVerifyOptions{
		VerifyAgainstObjects: true,
	}
}

// BitmapFamily implements [bitmap.Source] on s, returning nil when no active
// MIDX bitmap is present and returning [*object.CorruptError] when active MIDX
// bitmap data or its association is damaged.
func (s *Store) BitmapFamily(ctx context.Context) (*bitmap.Family, error) {
	res, err := s.OpenActiveBitmap(ctx, BitmapOpenOptions{Damage: bitmap.DamageError})
	if err != nil || res.Absent {
		return nil, err
	}
	return res.Family, nil
}

// OpenActiveBitmap opens and validates the .bitmap family attached to s's
// active single-file MIDX or incremental MIDX chain without modifying any file.
func (s *Store) OpenActiveBitmap(ctx context.Context, opts BitmapOpenOptions) (BitmapOpenResult, error) {
	if ctx == nil {
		panic("objmidx: nil context.Context is misuse")
	}
	if s != nil && strings.ContainsRune(s.packDir, '\x00') {
		return BitmapOpenResult{}, &filetree.OutsideRootError{
			Path:   s.packDir,
			Reason: "invalid host path",
		}
	}
	bindIfAllPacksLive := func(res BitmapOpenResult) {
		if res.Family == nil || res.Space == nil || s == nil || s.packSource == nil {
			return
		}
		space := res.Space
		isLive := func() bool {
			if s.packSource == nil {
				return false
			}
			snap, sErr := s.activeMIDXSnapshot(context.Background())
			if sErr != nil || snap == nil || len(snap.layers) != space.NumLayers() {
				return false
			}
			for i, l := range snap.layers {
				if l == nil || l.Checksum != space.Layer(i).TargetChecksum {
					return false
				}
			}
			return space.HasAllMIDXPacks(s.packSource.MIDXPacks())
		}
		if isLive() {
			res.Family.BindInventoryReader(s, isLive)
		}
	}
	if s != nil && s.tree != nil && strings.TrimSpace(s.packDir) == "" {
		res, err := OpenMIDXBitmapTree(ctx, s.tree, "", s.format, opts)
		if err == nil {
			bindIfAllPacksLive(res)
		}
		return res, err
	}
	if s == nil || strings.TrimSpace(s.packDir) == "" {
		return BitmapOpenResult{}, &object.CapabilityUnavailableError{
			Capability: "pack-directory",
			Subject:    "objmidx.Store.OpenActiveBitmap",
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

	osTree, err := filetree.OpenOS(s.packDir, filetree.OSOptions{
		Perm:       s.sharedPerm,
		CreateRoot: false,
	})
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return BitmapOpenResult{Absent: true}, nil
		}
		return BitmapOpenResult{}, translateMIDXTreeErr(s.packDir, err)
	}
	defer func() { _ = osTree.Close() }()

	res, err := openMIDXBitmapInTree(ctx, osTree, "", s.packDir, s.format, opts)
	if err == nil {
		bindIfAllPacksLive(res)
	}
	return res, err
}

// OpenMIDXBitmapTree opens and validates the .bitmap family attached to the
// active single-file MIDX or incremental MIDX chain under packDir in tree.
func OpenMIDXBitmapTree(
	ctx context.Context,
	tree filetree.Reader,
	packDir string,
	format object.Format,
	opts BitmapOpenOptions,
) (BitmapOpenResult, error) {
	if ctx == nil {
		panic("objmidx: nil context.Context is misuse")
	}
	if _, err := filetree.ValidatePath(packDir, true); err != nil {
		return BitmapOpenResult{}, err
	}
	if tree == nil {
		return BitmapOpenResult{}, &object.CapabilityUnavailableError{
			Capability: "filetree.Reader",
			Subject:    "objmidx.OpenMIDXBitmapTree",
		}
	}
	if !opts.Damage.Valid() {
		return BitmapOpenResult{}, &bitmap.InvalidOptionsError{
			Option: "Damage",
			Value:  fmt.Sprintf("%d", opts.Damage),
			Reason: "unknown bitmap damage policy",
		}
	}
	if !format.Valid() {
		return BitmapOpenResult{}, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return BitmapOpenResult{}, err
	}

	return openMIDXBitmapInTree(ctx, tree, packDir, "", format, opts)
}

type midxRawLayerSnapshot struct {
	midxRelPath string
	midxRepPath string
	midxBytes   []byte
	midxInfo    filetree.EntryInfo
	decoded     *midx.Decoded
	expectedID  object.ID
	revRelPath  string
	revInfo     filetree.EntryInfo
	revPresent  bool
	revBytes    []byte
	bmRelPath   string
	bmRepPath   string
	bmPresent   bool
	bmBytes     []byte
}

type activeMIDXSnapshot struct {
	absent      bool
	incremental bool
	controlRel  string
	controlRep  string
	controlInfo filetree.EntryInfo
	corruptErr  error
	layers      []midxRawLayerSnapshot
}

func loadActiveMIDXSnapshot(
	ctx context.Context,
	tree filetree.Reader,
	packRelDir string,
	hostPackDir string,
	format object.Format,
	readBitmaps bool,
) (activeMIDXSnapshot, error) {
	repPath := func(rel string) string {
		if hostPackDir != "" {
			if rel == "" {
				return hostPackDir
			}
			return filepath.Join(hostPackDir, filepath.FromSlash(rel))
		}
		return rel
	}

	singleRel := joinMIDXTreePath(packRelDir, "multi-pack-index")
	singleRep := repPath(singleRel)
	chainDirRel := joinMIDXTreePath(packRelDir, "multi-pack-index.d")
	chainRel := joinMIDXTreePath(chainDirRel, "multi-pack-index-chain")
	chainRep := repPath(chainRel)

	for range maxConsistentMIDXBitmapReads {
		if err := ctx.Err(); err != nil {
			return activeMIDXSnapshot{}, err
		}

		// 1. Check non-incremental multi-pack-index first.
		singleBytes, singleInfo, singlePresent, err := readConsistentMIDXTreeFile(ctx, tree, singleRel, singleRep)
		if err != nil {
			return activeMIDXSnapshot{}, err
		}
		if singlePresent {
			dec, dErr := midx.Decode(format, singleBytes)
			if dErr != nil {
				return activeMIDXSnapshot{
					controlRel: singleRel,
					controlRep: singleRep,
					corruptErr: toMIDXCorruptError(singleRep, dErr),
				}, nil
			}
			revRel := joinMIDXTreePath(packRelDir, "multi-pack-index-"+dec.Checksum.String()+".rev")
			revBytes, revInfo, revPres, rErr := readConsistentMIDXTreeFile(ctx, tree, revRel, repPath(revRel))
			if rErr != nil {
				return activeMIDXSnapshot{}, rErr
			}

			bmRel := joinMIDXTreePath(packRelDir, MIDXBitmapFilename(dec.Checksum))
			bmRep := repPath(bmRel)
			var bmBytes []byte
			var bmPres bool
			if readBitmaps {
				var bErr error
				bmBytes, _, bmPres, bErr = readConsistentMIDXTreeFile(ctx, tree, bmRel, bmRep)
				if bErr != nil {
					return activeMIDXSnapshot{}, bErr
				}
			}

			afterInfo, aErr := tree.Lstat(ctx, singleRel)
			if aErr != nil {
				if errors.Is(aErr, filetree.ErrNoEntry) {
					continue
				}
				return activeMIDXSnapshot{}, translateMIDXTreeErr(singleRep, aErr)
			}
			if !sameMIDXTreeSnapshot(singleInfo, afterInfo, len(singleBytes)) {
				continue
			}

			return activeMIDXSnapshot{
				incremental: false,
				controlRel:  singleRel,
				controlRep:  singleRep,
				controlInfo: afterInfo,
				layers: []midxRawLayerSnapshot{{
					midxRelPath: singleRel,
					midxRepPath: singleRep,
					midxBytes:   singleBytes,
					midxInfo:    afterInfo,
					decoded:     dec,
					expectedID:  dec.Checksum,
					revRelPath:  revRel,
					revInfo:     revInfo,
					revPresent:  revPres,
					revBytes:    revBytes,
					bmRelPath:   bmRel,
					bmRepPath:   bmRep,
					bmPresent:   bmPres,
					bmBytes:     bmBytes,
				}},
			}, nil
		}

		// 2. Check incremental multi-pack-index.d/multi-pack-index-chain.
		chainBytes, chainInfo, chainPresent, err := readConsistentMIDXTreeFile(ctx, tree, chainRel, chainRep)
		if err != nil {
			return activeMIDXSnapshot{}, err
		}
		if !chainPresent || len(bytes.TrimSpace(chainBytes)) == 0 {
			return activeMIDXSnapshot{absent: true}, nil
		}

		chainIDs, pErr := midx.ParseChain(format, chainBytes)
		if pErr != nil {
			return activeMIDXSnapshot{
				incremental: true,
				controlRel:  chainRel,
				controlRep:  chainRep,
				corruptErr:  toMIDXCorruptError(chainRep, pErr),
			}, nil
		}
		if len(chainIDs) == 0 {
			return activeMIDXSnapshot{absent: true}, nil
		}

		layers := make([]midxRawLayerSnapshot, 0, len(chainIDs))
		var layerCorrupt error
		changedMidRead := false

		for _, cid := range chainIDs {
			lRel := joinMIDXTreePath(chainDirRel, "multi-pack-index-"+cid.String()+".midx")
			lRep := repPath(lRel)
			lBytes, lInfo, lPres, lErr := readConsistentMIDXTreeFile(ctx, tree, lRel, lRep)
			if lErr != nil {
				return activeMIDXSnapshot{}, lErr
			}
			if !lPres {
				layerCorrupt = &object.CorruptError{
					Location: lRep,
					Detail:   "missing MIDX chain layer file",
				}
				break
			}
			dec, dErr := midx.Decode(format, lBytes)
			if dErr != nil {
				layerCorrupt = toMIDXCorruptError(lRep, dErr)
				break
			}
			if dec.Checksum != cid {
				layerCorrupt = &object.CorruptError{
					Location: lRep,
					Detail:   "MIDX layer filename checksum does not match trailer",
				}
				break
			}

			revRel := joinMIDXTreePath(chainDirRel, "multi-pack-index-"+cid.String()+".rev")
			revBytes, revInfo, revPres, rErr := readConsistentMIDXTreeFile(ctx, tree, revRel, repPath(revRel))
			if rErr != nil {
				return activeMIDXSnapshot{}, rErr
			}

			bmRel := joinMIDXTreePath(chainDirRel, MIDXBitmapFilename(cid))
			bmRep := repPath(bmRel)
			var bmBytes []byte
			var bmPres bool
			if readBitmaps {
				var bErr error
				bmBytes, _, bmPres, bErr = readConsistentMIDXTreeFile(ctx, tree, bmRel, bmRep)
				if bErr != nil {
					return activeMIDXSnapshot{}, bErr
				}
			}

			lAfter, laErr := tree.Lstat(ctx, lRel)
			if laErr != nil {
				if errors.Is(laErr, filetree.ErrNoEntry) {
					changedMidRead = true
					break
				}
				return activeMIDXSnapshot{}, translateMIDXTreeErr(lRep, laErr)
			}
			if !sameMIDXTreeSnapshot(lInfo, lAfter, len(lBytes)) {
				changedMidRead = true
				break
			}

			layers = append(layers, midxRawLayerSnapshot{
				midxRelPath: lRel,
				midxRepPath: lRep,
				midxBytes:   lBytes,
				midxInfo:    lAfter,
				decoded:     dec,
				expectedID:  cid,
				revRelPath:  revRel,
				revInfo:     revInfo,
				revPresent:  revPres,
				revBytes:    revBytes,
				bmRelPath:   bmRel,
				bmRepPath:   bmRep,
				bmPresent:   bmPres,
				bmBytes:     bmBytes,
			})
		}
		if changedMidRead {
			continue
		}

		afterChain, acErr := tree.Lstat(ctx, chainRel)
		if acErr != nil {
			if errors.Is(acErr, filetree.ErrNoEntry) {
				continue
			}
			return activeMIDXSnapshot{}, translateMIDXTreeErr(chainRep, acErr)
		}
		if !sameMIDXTreeSnapshot(chainInfo, afterChain, len(chainBytes)) {
			continue
		}
		// Ensure single multi-pack-index did not appear concurrently ahead of chain.
		if _, sStatErr := tree.Lstat(ctx, singleRel); sStatErr == nil {
			continue
		} else if !errors.Is(sStatErr, filetree.ErrNoEntry) {
			return activeMIDXSnapshot{}, translateMIDXTreeErr(singleRep, sStatErr)
		}

		if layerCorrupt != nil {
			return activeMIDXSnapshot{
				incremental: true,
				controlRel:  chainRel,
				controlRep:  chainRep,
				corruptErr:  layerCorrupt,
			}, nil
		}

		return activeMIDXSnapshot{
			incremental: true,
			controlRel:  chainRel,
			controlRep:  chainRep,
			controlInfo: afterChain,
			layers:      layers,
		}, nil
	}

	loc := singleRep
	if loc == "" {
		loc = "multi-pack-index"
	}
	return activeMIDXSnapshot{}, &object.StorageFailureError{
		Location: loc,
		Cause:    errors.New("MIDX or bitmap files concurrently replaced across bounded read attempts"),
	}
}

func hasAnyMIDXBitmapInDir(ctx context.Context, tree filetree.Reader, dirRel, repBase string) (string, bool, error) {
	entries, err := tree.ReadDir(ctx, dirRel)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return "", false, nil
		}
		return "", false, translateMIDXTreeErr(repBase, err)
	}
	for _, e := range entries {
		if e.Kind == filetree.KindRegular && strings.HasPrefix(e.Name, "multi-pack-index-") && strings.HasSuffix(e.Name, ".bitmap") {
			rel := joinMIDXTreePath(dirRel, e.Name)
			if repBase != "" && dirRel == "" {
				return filepath.Join(repBase, e.Name), true, nil
			}
			if repBase != "" && strings.HasSuffix(dirRel, "multi-pack-index.d") {
				return filepath.Join(repBase, "multi-pack-index.d", e.Name), true, nil
			}
			return rel, true, nil
		}
	}
	return "", false, nil
}

func openMIDXBitmapInTree(
	ctx context.Context,
	tree filetree.Reader,
	packRelDir string,
	hostPackDir string,
	format object.Format,
	opts BitmapOpenOptions,
) (BitmapOpenResult, error) {
	snap, err := loadActiveMIDXSnapshot(ctx, tree, packRelDir, hostPackDir, format, true)
	if err != nil {
		return BitmapOpenResult{}, err
	}
	if snap.absent {
		return BitmapOpenResult{Absent: true}, nil
	}

	onDamage := func(paths []string, loc string, dErr error) (BitmapOpenResult, error) {
		if opts.Damage == bitmap.DamageFallback {
			return BitmapOpenResult{
				Ignored:     true,
				Incremental: snap.incremental,
				Paths:       paths,
			}, nil
		}
		return BitmapOpenResult{}, toMIDXCorruptError(loc, dErr)
	}

	if snap.corruptErr != nil {
		searchDir := packRelDir
		if snap.incremental {
			searchDir = joinMIDXTreePath(packRelDir, "multi-pack-index.d")
		}
		bmFoundPath, anyBM, hErr := hasAnyMIDXBitmapInDir(ctx, tree, searchDir, hostPackDir)
		if hErr != nil {
			return BitmapOpenResult{}, hErr
		}
		if !anyBM {
			return BitmapOpenResult{
				Absent:      true,
				Incremental: snap.incremental,
			}, nil
		}
		return onDamage([]string{bmFoundPath}, snap.controlRep, snap.corruptErr)
	}

	tip := snap.layers[len(snap.layers)-1]
	if !tip.bmPresent {
		return BitmapOpenResult{
			Absent:      true,
			Incremental: snap.incremental,
			Paths:       []string{tip.bmRepPath},
		}, nil
	}

	paths := make([]string, len(snap.layers))
	layerInputs := make([]bitmap.MIDXLayerInput, len(snap.layers))
	rawBMBytes := make([][]byte, len(snap.layers))
	for i, l := range snap.layers {
		paths[i] = l.bmRepPath
		if !l.bmPresent {
			return onDamage(paths, l.bmRepPath, errors.New("missing base MIDX bitmap layer"))
		}
		layerInputs[i] = bitmap.MIDXLayerInput{
			MIDX:     l.decoded,
			RevBytes: l.revBytes,
			Location: l.midxRepPath,
		}
		rawBMBytes[i] = l.bmBytes
	}

	space, err := bitmap.NewMIDXChainPositionSpace(layerInputs)
	if err != nil {
		return onDamage(paths, tip.bmRepPath, err)
	}
	fam, err := bitmap.OpenChain(space, rawBMBytes, paths)
	if err != nil {
		return onDamage(paths, tip.bmRepPath, err)
	}

	return BitmapOpenResult{
		Incremental: snap.incremental,
		Paths:       paths,
		Space:       space,
		Family:      fam,
	}, nil
}

// WriteActiveBitmap builds and atomically publishes a .bitmap sidecar beside
// s's existing active single-file MIDX or incremental MIDX chain tip without
// modifying any MIDX or .rev bytes or creating a .bitmap.lock file.
func (s *Store) WriteActiveBitmap(
	ctx context.Context,
	source object.Reader,
	opts BitmapWriteOptions,
) (BitmapWriteResult, error) {
	if ctx == nil {
		panic("objmidx: nil context.Context is misuse")
	}
	if s != nil && strings.ContainsRune(s.packDir, '\x00') {
		return BitmapWriteResult{}, &filetree.OutsideRootError{
			Path:   s.packDir,
			Reason: "invalid host path",
		}
	}
	if s != nil && s.tree != nil && strings.TrimSpace(s.packDir) == "" {
		return WriteMIDXBitmapTree(ctx, source, s.tree, "", s.format, opts)
	}
	var storeFmt object.Format
	if s != nil {
		storeFmt = s.format
	}
	if err := preflightMIDXBitmapWrite(
		ctx,
		s != nil && strings.TrimSpace(s.packDir) != "",
		"pack-directory",
		"objmidx.Store.WriteActiveBitmap",
		source,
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
				Target: s.midxPath(),
				Reason: "no active multi-pack-index present",
			}
		}
		return BitmapWriteResult{}, translateMIDXTreeErr(s.packDir, err)
	}
	defer func() { _ = osTree.Close() }()

	built, snap, existedBefore, superseded, err := buildVerifiedMIDXBitmap(
		ctx,
		source,
		osTree,
		"",
		s.packDir,
		s.format,
		opts,
	)
	if err != nil {
		return BitmapWriteResult{}, err
	}

	tip := snap.layers[len(snap.layers)-1]
	if err := s.publishMIDXBitmapOS(ctx, tip.bmRepPath, built.Bytes, opts.afterRename, opts.syncDir); err != nil {
		return BitmapWriteResult{}, err
	}
	return makeMIDXBitmapWriteResult(tip.bmRepPath, snap.incremental, built, existedBefore, superseded), nil
}

// WriteMIDXBitmapTree builds and atomically publishes a .bitmap sidecar beside
// the existing active single-file MIDX or incremental MIDX chain tip under
// packDir in tree without modifying any MIDX or .rev bytes.
func WriteMIDXBitmapTree(
	ctx context.Context,
	source object.Reader,
	tree filetree.Tree,
	packDir string,
	format object.Format,
	opts BitmapWriteOptions,
) (BitmapWriteResult, error) {
	if ctx == nil {
		panic("objmidx: nil context.Context is misuse")
	}
	if _, err := filetree.ValidatePath(packDir, true); err != nil {
		return BitmapWriteResult{}, err
	}
	if err := preflightMIDXBitmapWrite(
		ctx,
		tree != nil,
		"filetree.Tree",
		"objmidx.WriteMIDXBitmapTree",
		source,
		format,
		opts,
	); err != nil {
		return BitmapWriteResult{}, err
	}

	built, snap, existedBefore, superseded, err := buildVerifiedMIDXBitmap(
		ctx,
		source,
		tree,
		packDir,
		"",
		format,
		opts,
	)
	if err != nil {
		return BitmapWriteResult{}, err
	}

	tip := snap.layers[len(snap.layers)-1]
	if err := publishMIDXBitmapInTree(ctx, tree, tip.bmRelPath, built.Bytes, opts.afterRename, opts.syncDir); err != nil {
		return BitmapWriteResult{}, err
	}
	return makeMIDXBitmapWriteResult(tip.bmRepPath, snap.incremental, built, existedBefore, superseded), nil
}

func buildVerifiedMIDXBitmap(
	ctx context.Context,
	source object.Reader,
	tree filetree.Reader,
	packRelDir string,
	hostPackDir string,
	format object.Format,
	opts BitmapWriteOptions,
) (bitmap.BuildResult, activeMIDXSnapshot, bool, []string, error) {
	snap, err := loadActiveMIDXSnapshot(ctx, tree, packRelDir, hostPackDir, format, true)
	if err != nil {
		return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, err
	}
	if snap.absent {
		target := joinMIDXTreePath(packRelDir, "multi-pack-index")
		if hostPackDir != "" {
			target = filepath.Join(hostPackDir, "multi-pack-index")
		}
		return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, &bitmap.WritingRefusedError{
			Target: target,
			Reason: "no active multi-pack-index present",
		}
	}
	if snap.corruptErr != nil {
		return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, snap.corruptErr
	}

	layerInputs := make([]bitmap.MIDXLayerInput, len(snap.layers))
	for i, l := range snap.layers {
		layerInputs[i] = bitmap.MIDXLayerInput{
			MIDX:     l.decoded,
			RevBytes: l.revBytes,
			Location: l.midxRepPath,
		}
	}

	space, err := bitmap.NewMIDXChainPositionSpace(layerInputs)
	if err != nil {
		return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, err
	}

	tip := snap.layers[len(snap.layers)-1]
	buildOpts := opts.Build
	if buildOpts.Location == "" {
		buildOpts.Location = tip.bmRepPath
	}

	if len(snap.layers) > 1 && buildOpts.BaseFamily == nil {
		nBase := len(snap.layers) - 1
		baseSpace, bErr := bitmap.NewMIDXChainPositionSpace(layerInputs[:nBase])
		if bErr != nil {
			return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, bErr
		}
		baseBytes := make([][]byte, nBase)
		basePaths := make([]string, nBase)
		for i := range nBase {
			bl := snap.layers[i]
			if !bl.bmPresent {
				return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, &bitmap.WritingRefusedError{
					Target: bl.bmRepPath,
					Reason: fmt.Sprintf("incremental MIDX base layer %d (%s) has no bitmap file", i, bl.expectedID),
				}
			}
			baseBytes[i] = bl.bmBytes
			basePaths[i] = bl.bmRepPath
		}
		baseFam, oErr := bitmap.OpenChain(baseSpace, baseBytes, basePaths)
		if oErr != nil {
			return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, oErr
		}
		buildOpts.BaseFamily = baseFam
	}

	if buildOpts.Selection == bitmap.SelectWindowed && len(buildOpts.Candidates) == 0 && opts.ScanTargetCommits {
		cands, cErr := bitmap.CollectTargetCandidates(ctx, source, space, buildOpts.PreferredCommits)
		if cErr != nil {
			return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, cErr
		}
		buildOpts.Candidates = cands
	}

	built, err := bitmap.Build(ctx, source, space, buildOpts)
	if err != nil {
		return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, err
	}

	// Re-verify active MIDX control file and layer files were not replaced or
	// removed while building.
	if err := verifyMIDXSnapshotUnchanged(ctx, tree, snap); err != nil {
		return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, err
	}

	var existedBefore bool
	if _, stErr := tree.Lstat(ctx, tip.bmRelPath); stErr == nil {
		existedBefore = true
	} else if !errors.Is(stErr, filetree.ErrNoEntry) {
		return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, translateMIDXTreeErr(tip.bmRepPath, stErr)
	}

	superseded, err := collectSupersededMIDXBitmaps(ctx, tree, packRelDir, hostPackDir, snap)
	if err != nil {
		return bitmap.BuildResult{}, activeMIDXSnapshot{}, false, nil, err
	}

	return built, snap, existedBefore, superseded, nil
}

func verifyMIDXSnapshotUnchanged(
	ctx context.Context,
	tree filetree.Reader,
	snap activeMIDXSnapshot,
) error {
	curCtrl, err := tree.Lstat(ctx, snap.controlRel)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return &bitmap.WritingRefusedError{
				Target: snap.controlRep,
				Reason: "active multi-pack-index was removed before bitmap publication",
			}
		}
		return translateMIDXTreeErr(snap.controlRep, err)
	}
	if !sameMIDXTreeMetadata(snap.controlInfo, curCtrl) {
		return &bitmap.WritingRefusedError{
			Target: snap.controlRep,
			Reason: "active multi-pack-index was concurrently replaced before bitmap publication",
		}
	}

	for _, l := range snap.layers {
		curLayer, lErr := tree.Lstat(ctx, l.midxRelPath)
		if lErr != nil {
			if errors.Is(lErr, filetree.ErrNoEntry) {
				return &bitmap.WritingRefusedError{
					Target: l.midxRepPath,
					Reason: "active MIDX layer was removed before bitmap publication",
				}
			}
			return translateMIDXTreeErr(l.midxRepPath, lErr)
		}
		if !sameMIDXTreeMetadata(l.midxInfo, curLayer) {
			return &bitmap.WritingRefusedError{
				Target: l.midxRepPath,
				Reason: "active MIDX layer was concurrently replaced before bitmap publication",
			}
		}
		if l.revPresent {
			curRev, rErr := tree.Lstat(ctx, l.revRelPath)
			if rErr != nil {
				if errors.Is(rErr, filetree.ErrNoEntry) {
					return &bitmap.WritingRefusedError{
						Target: l.midxRepPath,
						Reason: "active MIDX reverse index was removed before bitmap publication",
					}
				}
				return translateMIDXTreeErr(l.midxRepPath, rErr)
			}
			if !sameMIDXTreeMetadata(l.revInfo, curRev) {
				return &bitmap.WritingRefusedError{
					Target: l.midxRepPath,
					Reason: "active MIDX reverse index was concurrently replaced before bitmap publication",
				}
			}
		}
	}
	return nil
}

func collectSupersededMIDXBitmaps(
	ctx context.Context,
	tree filetree.Reader,
	packRelDir string,
	hostPackDir string,
	snap activeMIDXSnapshot,
) ([]string, error) {
	activeRelSet := make(map[string]bool, len(snap.layers))
	for _, l := range snap.layers {
		activeRelSet[l.bmRelPath] = true
	}

	var superseded []string
	for _, inChain := range []bool{false, true} {
		dirRel := packRelDir
		if inChain {
			dirRel = joinMIDXTreePath(packRelDir, "multi-pack-index.d")
		}
		repDir := dirRel
		if hostPackDir != "" {
			if inChain {
				repDir = filepath.Join(hostPackDir, "multi-pack-index.d")
			} else {
				repDir = hostPackDir
			}
		}
		entries, err := tree.ReadDir(ctx, dirRel)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				continue
			}
			return nil, translateMIDXTreeErr(repDir, err)
		}
		for _, e := range entries {
			if e.Kind != filetree.KindRegular {
				continue
			}
			if !strings.HasPrefix(e.Name, "multi-pack-index-") || !strings.HasSuffix(e.Name, ".bitmap") {
				continue
			}
			rel := joinMIDXTreePath(dirRel, e.Name)
			if activeRelSet[rel] {
				continue
			}
			if hostPackDir != "" {
				superseded = append(superseded, filepath.Join(repDir, e.Name))
			} else {
				superseded = append(superseded, rel)
			}
		}
	}
	slices.Sort(superseded)
	return superseded, nil
}

func (s *Store) publishMIDXBitmapOS(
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
		return mapMIDXLockfileErr(hostBMPath, hostBMPath, err)
	}
	defer func() { _ = tmp.Close() }()

	if _, err := tmp.Write(payload); err != nil {
		cErr := tmp.Cleanup()
		if cErr != nil {
			return &object.StorageFailureError{
				Location:   tmp.Path(),
				Cause:      mapMIDXLockfileErr(tmp.Path(), tmp.Path(), cErr),
				PriorCause: mapMIDXLockfileErr(tmp.Path(), tmp.Path(), err),
			}
		}
		return mapMIDXLockfileErr(tmp.Path(), tmp.Path(), err)
	}

	if err := tmp.Publish(ctx, hostBMPath); err != nil {
		return mapMIDXLockfileErr(hostBMPath, hostBMPath, err)
	}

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

func publishMIDXBitmapInTree(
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
		return translateMIDXTreeErr(bmRelPath, err)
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

func makeMIDXBitmapWriteResult(
	pathStr string,
	incremental bool,
	built bitmap.BuildResult,
	existedBefore bool,
	superseded []string,
) BitmapWriteResult {
	summary := BitmapUpdateSummary{
		Superseded: superseded,
	}
	if existedBefore {
		summary.Rewritten = []string{pathStr}
	} else {
		summary.Written = []string{pathStr}
	}
	return BitmapWriteResult{
		Path:             pathStr,
		Checksum:         built.Checksum,
		TargetChecksum:   built.TargetChecksum,
		Incremental:      incremental,
		File:             built.File,
		Family:           built.Family,
		SelectedCommits:  built.SelectedCommits,
		PseudoMergeCount: built.PseudoMergeCount,
		Summary:          summary,
	}
}

// VerifyActiveBitmap runs read-only structural and optional object-closure
// verification on the .bitmap family attached to s's active MIDX, returning
// inconsistencies as data without modifying any file.
func (s *Store) VerifyActiveBitmap(
	ctx context.Context,
	source object.Reader,
	opts BitmapVerifyOptions,
) (bitmap.VerifyReport, error) {
	if ctx == nil {
		panic("objmidx: nil context.Context is misuse")
	}
	if s != nil && strings.ContainsRune(s.packDir, '\x00') {
		return bitmap.VerifyReport{}, &filetree.OutsideRootError{
			Path:   s.packDir,
			Reason: "invalid host path",
		}
	}
	if s != nil && s.tree != nil && strings.TrimSpace(s.packDir) == "" {
		return VerifyMIDXBitmapTree(ctx, s.tree, "", s.format, source, opts)
	}
	if s == nil || strings.TrimSpace(s.packDir) == "" {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "pack-directory",
			Subject:    "objmidx.Store.VerifyActiveBitmap",
		}
	}
	if opts.VerifyAgainstObjects && source == nil {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "objmidx.Store.VerifyActiveBitmap",
		}
	}
	if !s.format.Valid() {
		return bitmap.VerifyReport{}, &object.InvalidIDError{Format: s.format}
	}
	if err := checkMIDXReaderMatchesFormat(s.format, source); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if err := ctx.Err(); err != nil {
		return bitmap.VerifyReport{}, err
	}

	osTree, err := filetree.OpenOS(s.packDir, filetree.OSOptions{
		Perm:       s.sharedPerm,
		CreateRoot: false,
	})
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return bitmap.VerifyReport{Absent: true}, nil
		}
		return bitmap.VerifyReport{}, translateMIDXTreeErr(s.packDir, err)
	}
	defer func() { _ = osTree.Close() }()

	return verifyMIDXBitmapInTree(ctx, osTree, "", s.packDir, s.format, source, opts)
}

// VerifyMIDXBitmapTree runs read-only structural and optional object-closure
// verification on the .bitmap family attached to the active MIDX under packDir
// in tree.
func VerifyMIDXBitmapTree(
	ctx context.Context,
	tree filetree.Reader,
	packDir string,
	format object.Format,
	source object.Reader,
	opts BitmapVerifyOptions,
) (bitmap.VerifyReport, error) {
	if ctx == nil {
		panic("objmidx: nil context.Context is misuse")
	}
	if _, err := filetree.ValidatePath(packDir, true); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if tree == nil {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "filetree.Reader",
			Subject:    "objmidx.VerifyMIDXBitmapTree",
		}
	}
	if opts.VerifyAgainstObjects && source == nil {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "objmidx.VerifyMIDXBitmapTree",
		}
	}
	if !format.Valid() {
		return bitmap.VerifyReport{}, &object.InvalidIDError{Format: format}
	}
	if err := checkMIDXReaderMatchesFormat(format, source); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if err := ctx.Err(); err != nil {
		return bitmap.VerifyReport{}, err
	}

	return verifyMIDXBitmapInTree(ctx, tree, packDir, "", format, source, opts)
}

func verifyMIDXBitmapInTree(
	ctx context.Context,
	tree filetree.Reader,
	packRelDir string,
	hostPackDir string,
	format object.Format,
	source object.Reader,
	opts BitmapVerifyOptions,
) (bitmap.VerifyReport, error) {
	snap, err := loadActiveMIDXSnapshot(ctx, tree, packRelDir, hostPackDir, format, true)
	if err != nil {
		return bitmap.VerifyReport{}, err
	}
	if snap.absent {
		return bitmap.VerifyReport{Absent: true}, nil
	}

	if snap.corruptErr != nil {
		searchDir := packRelDir
		if snap.incremental {
			searchDir = joinMIDXTreePath(packRelDir, "multi-pack-index.d")
		}
		bmFoundPath, anyBM, hErr := hasAnyMIDXBitmapInDir(ctx, tree, searchDir, hostPackDir)
		if hErr != nil {
			return bitmap.VerifyReport{}, hErr
		}
		if !anyBM {
			return bitmap.VerifyReport{Absent: true}, nil
		}
		return bitmap.VerifyReport{
			ExaminedFiles: []string{bmFoundPath},
			Findings: []bitmap.Finding{{
				Kind:       bitmap.FindingAssociationMismatch,
				Location:   bmFoundPath,
				EntryIndex: -1,
				Detail:     "associated MIDX is damaged: " + snap.corruptErr.Error(),
			}},
		}, nil
	}

	tip := snap.layers[len(snap.layers)-1]
	if !tip.bmPresent {
		return bitmap.VerifyReport{Absent: true}, nil
	}

	layerInputs := make([]bitmap.MIDXLayerInput, len(snap.layers))
	for i, l := range snap.layers {
		layerInputs[i] = bitmap.MIDXLayerInput{
			MIDX:     l.decoded,
			RevBytes: l.revBytes,
			Location: l.midxRepPath,
		}
	}

	space, err := bitmap.NewMIDXChainPositionSpace(layerInputs)
	if err != nil {
		insp := bitmap.InspectBytes(format, tip.bmBytes, nil)
		findings := make([]bitmap.Finding, 0, len(insp.Diagnostics)+1)
		for _, fd := range insp.Diagnostics {
			fd.Location = tip.bmRepPath
			findings = append(findings, fd)
		}
		findings = append(findings, bitmap.Finding{
			Kind:       bitmap.FindingAssociationMismatch,
			Location:   tip.bmRepPath,
			EntryIndex: -1,
			Detail:     "associated MIDX position mapping is invalid: " + err.Error(),
		})
		return bitmap.VerifyReport{
			ExaminedFiles: []string{tip.bmRepPath},
			Findings:      findings,
		}, nil
	}

	var (
		allPresent = true
		rawBytes   = make([][]byte, len(snap.layers))
		locations  = make([]string, len(snap.layers))
	)
	for i, l := range snap.layers {
		locations[i] = l.bmRepPath
		if !l.bmPresent {
			allPresent = false
			continue
		}
		rawBytes[i] = l.bmBytes
	}

	if allPresent {
		if opts.VerifyAgainstObjects {
			return bitmap.VerifyChainBytesAgainstObjects(ctx, space, rawBytes, locations, source)
		}
		return bitmap.VerifyChainBytes(space, rawBytes, locations)
	}

	var rep bitmap.VerifyReport
	for i, l := range snap.layers {
		if !l.bmPresent {
			rep.Findings = append(rep.Findings, bitmap.Finding{
				Kind:       bitmap.FindingAssociationMismatch,
				Location:   l.bmRepPath,
				EntryIndex: -1,
				Detail:     fmt.Sprintf("missing base MIDX bitmap layer %d", i),
			})
			continue
		}
		var (
			layerRep bitmap.VerifyReport
			lErr     error
		)
		if opts.VerifyAgainstObjects && i == len(snap.layers)-1 {
			layerRep, lErr = bitmap.VerifyBytesAgainstObjects(ctx, space, l.bmBytes, l.bmRepPath, source)
		} else {
			layerRep, lErr = bitmap.VerifyLayerBytes(space, i, l.bmBytes, l.bmRepPath)
		}
		if lErr != nil {
			return bitmap.VerifyReport{}, lErr
		}
		rep.ExaminedFiles = append(rep.ExaminedFiles, layerRep.ExaminedFiles...)
		rep.Findings = append(rep.Findings, layerRep.Findings...)
	}
	return rep, nil
}

// --- Preflight and Filetree Helpers ---

func joinMIDXTreePath(dir, elem string) string {
	if dir == "" {
		return elem
	}
	if elem == "" {
		return dir
	}
	return dir + "/" + elem
}

func checkMIDXReaderMatchesFormat(format object.Format, r object.Reader) error {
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

func preflightMIDXBitmapWrite(
	ctx context.Context,
	hasTargetCap bool,
	targetCapName string,
	subject string,
	source object.Reader,
	format object.Format,
	opts BitmapWriteOptions,
) error {
	if !hasTargetCap {
		return &object.CapabilityUnavailableError{
			Capability: targetCapName,
			Subject:    subject,
		}
	}
	return bitmap.PreflightWriteOptions(ctx, subject, source, format, opts.Build)
}

func readConsistentMIDXTreeFile(
	ctx context.Context,
	r filetree.Reader,
	relPath string,
	reportedLoc string,
) ([]byte, filetree.EntryInfo, bool, error) {
	for range maxConsistentMIDXBitmapReads {
		if err := ctx.Err(); err != nil {
			return nil, filetree.EntryInfo{}, false, err
		}
		infoBefore, err := r.Lstat(ctx, relPath)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				return nil, filetree.EntryInfo{}, false, nil
			}
			return nil, filetree.EntryInfo{}, false, translateMIDXTreeErr(reportedLoc, err)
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
			return nil, filetree.EntryInfo{}, false, translateMIDXTreeErr(reportedLoc, err)
		}
		infoAfter, err := r.Lstat(ctx, relPath)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) {
				continue
			}
			return nil, filetree.EntryInfo{}, false, translateMIDXTreeErr(reportedLoc, err)
		}
		if sameMIDXTreeSnapshot(infoBefore, infoAfter, len(data)) {
			return data, infoAfter, true, nil
		}
	}
	return nil, filetree.EntryInfo{}, false, &object.StorageFailureError{
		Location: reportedLoc,
		Cause:    errors.New("file concurrently replaced across bounded read attempts"),
	}
}

func sameMIDXTreeMetadata(a, b filetree.EntryInfo) bool {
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

func sameMIDXTreeSnapshot(before, after filetree.EntryInfo, readLen int) bool {
	if after.Kind != filetree.KindRegular {
		return false
	}
	if before.Size != after.Size || before.Size != uint64(readLen) {
		return false
	}
	return sameMIDXTreeMetadata(before, after)
}

func toMIDXCorruptError(location string, err error) *object.CorruptError {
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

func translateMIDXTreeErr(location string, err error) error {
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
