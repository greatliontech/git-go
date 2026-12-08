package idxfile

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
)

type cachedSharedIndex struct {
	valid         bool
	fromIndexTree bool
	name          string
	info          filetree.EntryInfo
	raw           []byte
	idx           *index.Index
}

func (s *Store) clearSharedCache() {
	s.sharedMu.Lock()
	s.sharedCache = cachedSharedIndex{}
	s.sharedMu.Unlock()
}

func (s *Store) invalidateSharedCacheIfNamed(name string) {
	s.sharedMu.Lock()
	if s.sharedCache.valid && s.sharedCache.name == name {
		s.sharedCache = cachedSharedIndex{}
	}
	s.sharedMu.Unlock()
}

func (s *Store) lookupSharedCache(fromIndexTree bool, name string, info filetree.EntryInfo, raw []byte) (*index.Index, bool) {
	s.sharedMu.Lock()
	defer s.sharedMu.Unlock()
	if !s.sharedCache.valid || s.sharedCache.fromIndexTree != fromIndexTree || s.sharedCache.name != name {
		return nil, false
	}
	if !sameCacheEntryInfo(info, s.sharedCache.info) || !bytes.Equal(raw, s.sharedCache.raw) {
		return nil, false
	}
	return s.sharedCache.idx.Clone(), true
}

func (s *Store) storeSharedCache(fromIndexTree bool, name string, info filetree.EntryInfo, raw []byte, idx *index.Index) {
	rawCopy := slices.Clone(raw)
	idxCopy := idx.Clone()
	s.sharedMu.Lock()
	s.sharedCache = cachedSharedIndex{
		valid:         true,
		fromIndexTree: fromIndexTree,
		name:          name,
		info:          info,
		raw:           rawCopy,
		idx:           idxCopy,
	}
	s.sharedMu.Unlock()
}

func (s *Store) readSharedIndex(ctx context.Context, expectedSharedID object.ID) (*index.Index, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sharedName := sharedIndexPrefix + expectedSharedID.String()

	readTree := s.sharedTree
	fromIndexTree := false
	info, err := readTree.Lstat(ctx, sharedName)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) && s.hasSeparateSharedTree && s.tree != nil {
			altInfo, altErr := s.tree.Lstat(ctx, sharedName)
			if altErr == nil {
				readTree = s.tree
				fromIndexTree = true
				info = altInfo
				err = nil
			} else if !errors.Is(altErr, filetree.ErrNoEntry) {
				return nil, translateTreeError(sharedName, "read", altErr)
			}
		}
	}
	if err != nil {
		return nil, translateTreeError(sharedName, "read", err)
	}
	if info.Kind != filetree.KindRegular {
		return nil, &index.StorageFailureError{
			Path: sharedName,
			Op:   "read",
			Err:  fmt.Errorf("shared index entry %q has non-regular kind %v", sharedName, info.Kind),
		}
	}

	raw, rErr := readTree.ReadFile(ctx, sharedName)
	if rErr != nil {
		return nil, translateTreeError(sharedName, "read", rErr)
	}

	if cached, ok := s.lookupSharedCache(fromIndexTree, sharedName, info, raw); ok {
		return cached, nil
	}

	sharedIdx, dErr := dirc.Decode(raw, dirc.DecodeOptions{
		Format:            s.format,
		File:              sharedName,
		Validator:         s.opts.Validator,
		ExtensionDecoders: s.opts.ExtensionDecoders,
	})
	if dErr != nil {
		return nil, attachCorruptFileIfEmpty(dErr, sharedName)
	}
	if sharedIdx.SkipHash() || sharedIdx.Checksum() != expectedSharedID {
		return nil, &index.CorruptError{
			File:   sharedName,
			Offset: -1,
			Reason: fmt.Sprintf("shared index digest mismatch: expected %s, got %s (skipHash=%v)", expectedSharedID, sharedIdx.Checksum(), sharedIdx.SkipHash()),
		}
	}

	s.storeSharedCache(fromIndexTree, sharedName, info, raw, sharedIdx)
	return sharedIdx.Clone(), nil
}

func (s *Store) encodeCommitPayload(
	ctx context.Context,
	next *index.Index,
	baseShared *index.Index,
	baseSharedID object.ID,
) ([]byte, *dirc.SplitDelta, bool, error) {
	allowSparse := next.HasSparseDirs()
	encOpts := dirc.EncodeOptions{
		Version:         s.opts.Version,
		SkipHash:        s.opts.SkipHash,
		WriteCacheTree:  s.opts.WriteCacheTree,
		AllowSparseDirs: allowSparse,
	}

	if !s.opts.SplitIndex {
		localBytes, err := dirc.Encode(next, encOpts)
		if err != nil {
			return nil, nil, false, err
		}
		return localBytes, nil, true, nil
	}

	if baseShared != nil &&
		baseSharedID.IsSet() &&
		!baseSharedID.IsAbsent() &&
		!baseShared.HasSparseDirs() &&
		!allowSparse &&
		s.opts.MaxSplitPercent > 0 {
		delta, err := dirc.DiffSplit(baseShared, next, baseSharedID)
		if err != nil {
			return nil, nil, false, err
		}
		localCount := len(delta.Replacements) + len(delta.Added)
		rollover := s.opts.MaxSplitPercent < 100 &&
			int64(next.EntryCount())*int64(s.opts.MaxSplitPercent) < int64(localCount)*100
		if !rollover {
			delta.SkipHash = encOpts.SkipHash
			delta.SparseDirs = false
			localBytes, encErr := dirc.EncodeSplit(delta, encOpts)
			if encErr != nil {
				return nil, nil, false, encErr
			}
			return localBytes, delta, false, nil
		}
	}

	sharedID, sharedBytes, localBytes, err := dirc.Split(next, encOpts)
	if err != nil {
		return nil, nil, false, err
	}
	sharedName := sharedIndexPrefix + sharedID.String()
	if err := s.publishSharedIndex(ctx, sharedName, sharedID, sharedBytes, next); err != nil {
		return nil, nil, false, err
	}
	if s.opts.afterSharedPublish != nil {
		s.opts.afterSharedPublish(sharedName)
	}
	return localBytes, nil, false, nil
}

func (s *Store) publishSharedIndex(
	ctx context.Context,
	sharedName string,
	sharedID object.ID,
	sharedBytes []byte,
	full *index.Index,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fl, err := s.sharedTree.LockFile(ctx, sharedName, filetree.LockOptions{
		WriteOptions: filetree.WriteOptions{
			CreateParents: s.opts.CreateParents,
		},
		WaitBound:    s.opts.WaitBound,
		CompanionPID: s.opts.CompanionPID,
	})
	if err != nil {
		return translateTreeError(sharedName, "publish", err)
	}
	if _, err := fl.Write(sharedBytes); err != nil {
		return translateTreeError(sharedName, "publish", errors.Join(err, fl.Rollback()))
	}
	if err := ctx.Err(); err != nil {
		return index.CombineRollbackError(err, fl.Rollback(), sharedName+".lock")
	}
	if err := fl.Commit(); err != nil {
		return translateTreeError(sharedName, "publish", errors.Join(err, fl.Rollback()))
	}

	info, lstatErr := s.sharedTree.Lstat(context.Background(), sharedName)
	if lstatErr == nil && info.Kind == filetree.KindRegular && info.Size == uint64(len(sharedBytes)) {
		cachedIdx := full.Clone()
		if s.opts.Validator != nil && cachedIdx.Validator() == nil {
			cachedIdx.SetValidator(s.opts.Validator)
		}
		if len(sharedBytes) >= 8 {
			encVer := binary.BigEndian.Uint32(sharedBytes[4:8])
			if encVer >= 2 && encVer <= 4 {
				_ = cachedIdx.SetVersion(encVer)
			}
		}
		_ = cachedIdx.SetResolveUndo(nil)
		cachedIdx.SetCacheTree(nil)
		for _, ext := range cachedIdx.Extensions() {
			cachedIdx.DeleteExtension(ext.Signature)
		}
		cachedIdx.SetChecksum(sharedID)
		cachedIdx.SetSkipHash(false)
		s.storeSharedCache(false, sharedName, info, sharedBytes, cachedIdx)
	} else {
		s.invalidateSharedCacheIfNamed(sharedName)
	}
	return nil
}

// PruneSharedIndexes removes non-active `sharedindex.<hex>` files in the
// store's shared-index directory or tree whose modification times are not after
// expireBefore, returning the sorted names of removed files. The active shared
// index referenced by the current index file (if any) is never removed even if
// expireBefore is in the future.
func (s *Store) PruneSharedIndexes(ctx context.Context, expireBefore time.Time) ([]string, error) {
	if ctx == nil {
		panic("idxfile: nil context.Context in Store.PruneSharedIndexes is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, &index.StorageFailureError{
			Path: defaultIndexFileName,
			Op:   "prune-shared",
			Err:  errStoreClosed,
		}
	}
	if err := s.opts.Validate(); err != nil {
		return nil, err
	}
	if err := s.checkClosed("prune-shared"); err != nil {
		return nil, err
	}

	var activeSharedID object.ID
	dec, err := s.readDecoded(ctx)
	if err != nil {
		return nil, err
	}
	if dec.Present && dec.Split != nil && dec.Split.Link.SharedID.IsSet() && !dec.Split.Link.SharedID.IsAbsent() {
		activeSharedID = dec.Split.Link.SharedID
	}

	entries, err := s.sharedTree.ReadDir(ctx, "")
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) {
			return nil, nil
		}
		return nil, translateTreeError(".", "readdir", err)
	}

	var pruned []string
	for _, entry := range entries {
		if entry.Kind != filetree.KindRegular || !strings.HasPrefix(entry.Name, sharedIndexPrefix) {
			continue
		}
		hexPart := strings.TrimPrefix(entry.Name, sharedIndexPrefix)
		id, pErr := object.ParseID(s.format, hexPart)
		if pErr != nil {
			continue
		}
		if activeSharedID.IsSet() && id == activeSharedID {
			continue
		}

		info, sErr := s.sharedTree.Lstat(ctx, entry.Name)
		if sErr != nil {
			if errors.Is(sErr, filetree.ErrNoEntry) {
				continue
			}
			return nil, translateTreeError(entry.Name, "lstat", sErr)
		}
		if info.Kind != filetree.KindRegular || !info.HasModTime || info.ModTime.After(expireBefore) {
			continue
		}

		if rErr := s.sharedTree.Remove(ctx, entry.Name); rErr != nil {
			if errors.Is(rErr, filetree.ErrNoEntry) {
				continue
			}
			return nil, translateTreeError(entry.Name, "remove", rErr)
		}
		s.invalidateSharedCacheIfNamed(entry.Name)
		pruned = append(pruned, entry.Name)
	}

	slices.Sort(pruned)
	return pruned, nil
}
