package dirc

import (
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/object"
)

// LinkExtension represents the `link` split-index extension.
type LinkExtension struct {
	SharedID      object.ID
	DeleteBitmap  *ewah.Bitmap
	ReplaceBitmap *ewah.Bitmap
}

// Signature returns [SigLink] (`"link"`).
func (LinkExtension) Signature() ExtensionSignature {
	return SigLink
}

// CloneLinkExtension returns a deep copy of link.
func CloneLinkExtension(link LinkExtension) LinkExtension {
	return LinkExtension{
		SharedID:      link.SharedID,
		DeleteBitmap:  link.DeleteBitmap.Clone(),
		ReplaceBitmap: link.ReplaceBitmap.Clone(),
	}
}

// EncodeExtension encodes the `link` extension payload. Both EWAH bitmaps are
// always emitted after the shared digest.
func (link LinkExtension) EncodeExtension(format object.Format) ([]byte, error) {
	if !format.Valid() {
		return nil, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for link encoding", Err: &object.InvalidIDError{Format: format}}
	}
	if !isZeroID(link.SharedID) && link.SharedID.Format() != format {
		return nil, &index.InvalidEntryError{Reason: "link shared digest format mismatch"}
	}
	var rawBuf [object.SHA256RawSize]byte
	raw := rawBuf[:format.RawSize()]
	if !isZeroID(link.SharedID) {
		raw = link.SharedID.AppendRawBytes(rawBuf[:0])
	}
	delBM := link.DeleteBitmap
	if delBM == nil {
		delBM = ewah.New()
	}
	repBM := link.ReplaceBitmap
	if repBM == nil {
		repBM = ewah.New()
	}
	delBytes := delBM.Encode()
	repBytes := repBM.Encode()
	out := make([]byte, 0, len(raw)+len(delBytes)+len(repBytes))
	out = append(out, raw...)
	out = append(out, delBytes...)
	out = append(out, repBytes...)
	return out, nil
}

// DecodeLinkExtension decodes a `link` extension payload, rejecting
// digest-only payloads without the two EWAH bitmaps.
func DecodeLinkExtension(data []byte, format object.Format, extOffset int64) (LinkExtension, error) {
	if !format.Valid() {
		return LinkExtension{}, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for link decoding", Err: &object.InvalidIDError{Format: format}}
	}
	rawLen := format.RawSize()
	if len(data) <= rawLen {
		return LinkExtension{}, &index.CorruptError{
			Offset: extOffset,
			Reason: fmt.Sprintf("corrupt link extension: payload length %d missing EWAH bitmaps", len(data)),
		}
	}
	rawDigest := data[:rawLen]
	var sharedID object.ID
	allZero := true
	for _, b := range rawDigest {
		if b != 0 {
			allZero = false
			break
		}
	}
	if !allZero {
		var err error
		sharedID, err = object.IDFromRawBytes(format, rawDigest)
		if err != nil {
			return LinkExtension{}, &index.CorruptError{
				Offset: extOffset,
				Reason: "invalid shared digest in link extension",
				Err:    err,
			}
		}
	}

	pos := rawLen
	delBM, n, err := ewah.Decode(data[pos:])
	if err != nil {
		return LinkExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "corrupt delete bitmap in link extension",
			Err:    err,
		}
	}
	pos += n
	if pos >= len(data) {
		return LinkExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "missing replace bitmap in link extension",
		}
	}
	repBM, n, err := ewah.Decode(data[pos:])
	if err != nil {
		return LinkExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "corrupt replace bitmap in link extension",
			Err:    err,
		}
	}
	pos += n
	if pos != len(data) {
		return LinkExtension{}, &index.CorruptError{
			Offset: extOffset + int64(pos),
			Reason: "trailing garbage at end of link extension",
		}
	}
	return LinkExtension{
		SharedID:      sharedID,
		DeleteBitmap:  delBM,
		ReplaceBitmap: repBM,
	}, nil
}

// ReplacementEntry holds the replacement metadata and object ID for a shared
// base entry referenced by [LinkExtension.ReplaceBitmap] without carrying a
// path.
type ReplacementEntry struct {
	Mode  object.Mode
	ID    object.ID
	Stage index.Stage
	Flags index.Flags
	Stat  index.Stat
}

// SplitDelta represents a decoded or computed differential split-index payload
// relative to a shared base index.
type SplitDelta struct {
	Format           object.Format
	Version          uint32
	SkipHash         bool
	Checksum         object.ID
	SparseDirs       bool
	Link             LinkExtension
	Replacements     []ReplacementEntry
	Added            []index.Entry
	ResolveUndo      []index.ResolveUndoEntry
	CacheTree        *index.CacheTree
	CustomExtensions []index.CustomExtension
	Extensions       []Extension
}

func validateReplacementEntry(r ReplacementEntry, format object.Format) error {
	if index.ValidateEntryMode(r.Mode, false) != nil {
		return fmt.Errorf("invalid replacement entry mode %06o", uint32(r.Mode))
	}
	if isZeroID(r.ID) {
		return fmt.Errorf("zero object ID on replacement entry")
	}
	if format.Valid() && r.ID.Format() != format {
		return fmt.Errorf("replacement entry object ID format %v does not match %v", r.ID.Format(), format)
	}
	if !r.Stage.Valid() {
		return fmt.Errorf("invalid stage %d on replacement entry", r.Stage)
	}
	if r.Flags.IntentToAdd && r.Stage != index.StageMerged {
		return fmt.Errorf("intent-to-add flag is invalid at conflict stage %d", r.Stage)
	}
	return nil
}

// DiffSplit computes a differential [*SplitDelta] expressing full relative to
// shared.
func DiffSplit(shared *index.Index, full *index.Index, sharedID object.ID) (*SplitDelta, error) {
	if shared == nil || full == nil {
		return nil, &index.InvalidEntryError{Reason: "nil index in DiffSplit"}
	}
	if shared.Format() != full.Format() {
		return nil, &index.InvalidEntryError{Reason: "shared and full format mismatch"}
	}
	if !isZeroID(sharedID) && sharedID.Format() != full.Format() {
		return nil, &index.InvalidEntryError{Reason: "sharedID format mismatch"}
	}

	sharedEntries := shared.Entries()
	fullEntries := full.Entries()

	delBM := ewah.New()
	repBM := ewah.New()
	var replacements []ReplacementEntry
	matchedFull := make([]bool, len(fullEntries))

	for basePos, baseEntry := range sharedEntries {
		fullPos, found := slices.BinarySearchFunc(fullEntries, baseEntry, func(a, b index.Entry) int {
			return index.CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
		})
		if !found {
			_ = delBM.Set(uint64(basePos))
			continue
		}
		matchedFull[fullPos] = true
		fullEntry := fullEntries[fullPos]
		if !index.EntryEqualValue(baseEntry, fullEntry) {
			_ = repBM.Set(uint64(basePos))
			replacements = append(replacements, ReplacementEntry{
				Mode:  fullEntry.Mode,
				ID:    fullEntry.ID,
				Stage: fullEntry.Stage,
				Flags: fullEntry.Flags,
				Stat:  fullEntry.Stat,
			})
		}
	}

	var added []index.Entry
	for i, fullEntry := range fullEntries {
		if !matchedFull[i] {
			added = append(added, fullEntry)
		}
	}

	return &SplitDelta{
		Format:           full.Format(),
		Version:          full.StoredVersion(),
		SkipHash:         full.SkipHash(),
		SparseDirs:       full.HasSparseDirs(),
		Link:             LinkExtension{SharedID: sharedID, DeleteBitmap: delBM, ReplaceBitmap: repBM},
		Replacements:     replacements,
		Added:            added,
		ResolveUndo:      full.ResolveUndo(),
		CacheTree:        full.CacheTree(),
		CustomExtensions: full.Extensions(),
	}, nil
}

// MergeSplit reconstructs the full [*index.Index] from shared and delta.
func MergeSplit(shared *index.Index, delta *SplitDelta, validator index.EntryValidator) (*index.Index, error) {
	if delta == nil {
		return nil, &index.InvalidEntryError{Reason: "nil split delta in MergeSplit"}
	}
	format := delta.Format
	if !format.Valid() && shared != nil {
		format = shared.Format()
	}
	if !format.Valid() && !isZeroID(delta.Link.SharedID) {
		format = delta.Link.SharedID.Format()
	}
	if !format.Valid() {
		return nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v in MergeSplit", delta.Format),
			Err:    &object.InvalidIDError{Format: delta.Format},
		}
	}

	delBM := delta.Link.DeleteBitmap
	if delBM == nil {
		delBM = ewah.New()
	}
	repBM := delta.Link.ReplaceBitmap
	if repBM == nil {
		repBM = ewah.New()
	}

	// Zero shared digest means no shared-index dependency.
	if isZeroID(delta.Link.SharedID) {
		if delBM.Popcount() > 0 || repBM.Popcount() > 0 {
			return nil, &index.CorruptError{
				Offset: -1,
				Reason: "non-empty delete or replace bitmap with zero shared digest in link extension",
			}
		}
		if len(delta.Replacements) > 0 {
			return nil, &index.CorruptError{
				Offset: -1,
				Reason: "nameless replacement entry with zero shared digest in link extension",
			}
		}
		ver := delta.Version
		if ver < 2 || ver > 4 {
			ver = 2
		}
		merged, err := index.NewFromOrderedEntries(format, ver, delta.Added, delta.SparseDirs, validator)
		if err != nil {
			return nil, err
		}
		if len(delta.ResolveUndo) > 0 {
			if err := validateAndApplyResolveUndo(merged, delta.ResolveUndo, format, validator); err != nil {
				return nil, err
			}
		}
		if delta.CacheTree != nil {
			merged.SetCacheTree(index.CloneCacheTree(delta.CacheTree))
		}
		merged.SetSkipHash(delta.SkipHash)
		merged.SetChecksum(delta.Checksum)
		merged.SetSparseDirs(delta.SparseDirs)
		for _, ce := range delta.CustomExtensions {
			_ = merged.SetExtension(ce.Signature, ce.Payload)
		}
		return merged, nil
	}

	if shared == nil {
		return nil, &index.CorruptError{
			Offset: -1,
			Reason: fmt.Sprintf("missing shared index for digest %s", delta.Link.SharedID),
		}
	}
	if delta.Format.Valid() && shared.Format() != delta.Format {
		return nil, &index.CorruptError{
			Offset: -1,
			Reason: fmt.Sprintf("shared index format %v does not match local format %v", shared.Format(), delta.Format),
		}
	}
	format = shared.Format()
	if delta.Link.SharedID.Format() != format {
		return nil, &index.CorruptError{
			Offset: -1,
			Reason: "shared digest format mismatch in link extension",
		}
	}
	if !isZeroID(delta.Link.SharedID) && (shared.SkipHash() || (!isZeroID(shared.Checksum()) && shared.Checksum() != delta.Link.SharedID)) {
		return nil, &index.CorruptError{
			Offset: -1,
			Reason: fmt.Sprintf("shared index digest mismatch: link expects %s, shared has %s (skipHash=%v)", delta.Link.SharedID, shared.Checksum(), shared.SkipHash()),
		}
	}

	sharedEntries := shared.Entries()
	baseEntries := slices.Clone(sharedEntries)
	baseLen := len(baseEntries)

	// Verify bitmap bounds and disjointness.
	var boundsErr error
	deleted := make([]bool, baseLen)
	delBM.EachBit(func(pos uint64) bool {
		if pos >= uint64(baseLen) {
			boundsErr = &index.CorruptError{
				Offset: -1,
				Reason: fmt.Sprintf("split-index delete position %d exceeds shared entry count %d", pos, baseLen),
			}
			return false
		}
		deleted[int(pos)] = true
		return true
	})
	if boundsErr != nil {
		return nil, boundsErr
	}

	repIdx := 0
	repBM.EachBit(func(pos uint64) bool {
		if pos >= uint64(baseLen) {
			boundsErr = &index.CorruptError{
				Offset: -1,
				Reason: fmt.Sprintf("split-index replace position %d exceeds shared entry count %d", pos, baseLen),
			}
			return false
		}
		if deleted[int(pos)] {
			boundsErr = &index.CorruptError{
				Offset: -1,
				Reason: fmt.Sprintf("split-index entry %d marked as both deleted and replaced", pos),
			}
			return false
		}
		if repIdx >= len(delta.Replacements) {
			boundsErr = &index.CorruptError{
				Offset: -1,
				Reason: fmt.Sprintf("split-index replace count %d exceeds replacement entry count %d", repBM.Popcount(), len(delta.Replacements)),
			}
			return false
		}
		r := delta.Replacements[repIdx]
		if vErr := validateReplacementEntry(r, format); vErr != nil {
			boundsErr = &index.CorruptError{
				Offset: -1,
				Path:   baseEntries[int(pos)].Path,
				Reason: vErr.Error(),
			}
			return false
		}
		baseEntries[int(pos)] = index.Entry{
			Path:  baseEntries[int(pos)].Path,
			Mode:  r.Mode,
			ID:    r.ID,
			Stage: r.Stage,
			Flags: r.Flags,
			Stat:  r.Stat,
		}
		repIdx++
		return true
	})
	if boundsErr != nil {
		return nil, boundsErr
	}
	if repIdx != len(delta.Replacements) {
		return nil, &index.CorruptError{
			Offset: -1,
			Reason: fmt.Sprintf("split-index replacement count %d does not match replace bitmap popcount %d", len(delta.Replacements), repIdx),
		}
	}

	survivingBase := make([]index.Entry, 0, baseLen-delBM.Popcount())
	for i, e := range baseEntries {
		if !deleted[i] {
			survivingBase = append(survivingBase, e)
		}
	}

	addedEntries := delta.Added
	for i, e := range addedEntries {
		if e.Path == "" {
			return nil, &index.CorruptError{
				Offset: -1,
				Reason: fmt.Sprintf("split-index added entry %d has empty path", repIdx+i),
			}
		}
		if i > 0 && index.CompareEntryKey(addedEntries[i-1].Path, addedEntries[i-1].Stage, e.Path, e.Stage) >= 0 {
			return nil, &index.CorruptError{
				Offset: -1,
				Path:   e.Path,
				Reason: "unordered added entries in split index",
			}
		}
	}

	combined := make([]index.Entry, 0, len(survivingBase)+len(addedEntries))
	i, j := 0, 0
	for i < len(survivingBase) && j < len(addedEntries) {
		cmp := index.CompareEntryKey(survivingBase[i].Path, survivingBase[i].Stage, addedEntries[j].Path, addedEntries[j].Stage)
		switch {
		case cmp < 0:
			combined = append(combined, survivingBase[i])
			i++
		case cmp > 0:
			combined = append(combined, addedEntries[j])
			j++
		default:
			combined = append(combined, addedEntries[j])
			i++
			j++
		}
	}
	combined = append(combined, survivingBase[i:]...)
	combined = append(combined, addedEntries[j:]...)

	allowSparse := delta.SparseDirs || shared.HasSparseDirs()
	ver := delta.Version
	if ver < 2 || ver > 4 {
		ver = shared.StoredVersion()
	}
	if ver < 2 || ver > 4 {
		ver = 2
	}
	merged, err := index.NewFromOrderedEntries(format, ver, combined, allowSparse, validator)
	if err != nil {
		return nil, err
	}

	if len(delta.ResolveUndo) > 0 {
		if err := validateAndApplyResolveUndo(merged, delta.ResolveUndo, format, validator); err != nil {
			return nil, err
		}
	}

	var ct *index.CacheTree
	if delta.CacheTree != nil {
		ct = index.CloneCacheTree(delta.CacheTree)
	} else if sharedCT := shared.CacheTree(); sharedCT != nil {
		ct = index.CloneCacheTree(sharedCT)
	}
	if ct != nil {
		if delta.CacheTree == nil {
			for idxPos, del := range deleted {
				if del {
					index.InvalidateCacheTreePath(ct, sharedEntries[idxPos].Path)
				}
			}
			repBM.EachBit(func(pos uint64) bool {
				orig := sharedEntries[int(pos)]
				repl := baseEntries[int(pos)]
				if !index.EntryEqualLogical(orig, repl) {
					index.InvalidateCacheTreePath(ct, orig.Path)
				}
				return true
			})
			for _, e := range addedEntries {
				index.InvalidateCacheTreePath(ct, e.Path)
			}
		}
		merged.SetCacheTree(ct)
	}

	merged.SetSkipHash(delta.SkipHash)
	merged.SetChecksum(delta.Checksum)
	merged.SetSparseDirs(allowSparse)
	for _, ce := range delta.CustomExtensions {
		_ = merged.SetExtension(ce.Signature, ce.Payload)
	}
	return merged, nil
}

func validateAndApplyResolveUndo(
	dst *index.Index,
	entries []index.ResolveUndoEntry,
	format object.Format,
	validator index.EntryValidator,
) error {
	for _, r := range entries {
		if err := index.ValidateResolveUndoEntry(r, format, validator); err != nil {
			return &index.CorruptError{
				Offset: -1,
				Path:   r.Path,
				Reason: err.Error(),
				Err:    err,
			}
		}
	}
	if err := dst.SetResolveUndo(entries); err != nil {
		return &index.CorruptError{
			Offset: -1,
			Reason: err.Error(),
			Err:    err,
		}
	}
	return nil
}

// EncodeSplit serializes a differential [*SplitDelta] into `DIRC` v2, v3, or v4
// wire bytes carrying its `link` extension.
func EncodeSplit(delta *SplitDelta, opts EncodeOptions) ([]byte, error) {
	if delta == nil {
		return nil, &index.InvalidEntryError{Reason: "nil split delta in EncodeSplit"}
	}
	format := delta.Format
	if !format.Valid() && !isZeroID(delta.Link.SharedID) {
		format = delta.Link.SharedID.Format()
	}
	if !format.Valid() {
		for _, r := range delta.Replacements {
			if r.ID.Format().Valid() {
				format = r.ID.Format()
				break
			}
		}
	}
	if !format.Valid() {
		for _, e := range delta.Added {
			if e.ID.Format().Valid() {
				format = e.ID.Format()
				break
			}
		}
	}
	if !format.Valid() {
		return nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid split delta object format %v", delta.Format),
			Err:    &object.InvalidIDError{Format: delta.Format},
		}
	}

	reqVersion := opts.Version
	if reqVersion == 0 {
		reqVersion = delta.Version
	}
	if reqVersion == 0 {
		reqVersion = 2
	}
	if reqVersion < 2 || reqVersion > 4 {
		return nil, &index.InvalidOptionError{
			Field:  "Version",
			Reason: fmt.Sprintf("unsupported index version %d (must be 2, 3, or 4)", reqVersion),
		}
	}

	repCount := 0
	if delta.Link.ReplaceBitmap != nil {
		repCount = delta.Link.ReplaceBitmap.Popcount()
	}
	if len(delta.Replacements) != repCount {
		return nil, &index.InvalidEntryError{
			Reason: fmt.Sprintf("split delta replacements length %d does not match replace bitmap popcount %d", len(delta.Replacements), repCount),
		}
	}
	if isZeroID(delta.Link.SharedID) {
		delCount := 0
		if delta.Link.DeleteBitmap != nil {
			delCount = delta.Link.DeleteBitmap.Popcount()
		}
		if delCount > 0 || repCount > 0 {
			return nil, &index.InvalidEntryError{
				Reason: "non-empty delete or replace bitmap with zero shared digest in link extension",
			}
		}
	}

	wireEntries := make([]wireEntry, 0, len(delta.Replacements)+len(delta.Added))
	hasExtended := false
	hasSparseDirEntries := false

	for _, r := range delta.Replacements {
		if err := validateReplacementEntry(r, format); err != nil {
			return nil, &index.InvalidEntryError{Reason: err.Error()}
		}
		if r.Flags.IntentToAdd || r.Flags.SkipWorktree {
			hasExtended = true
		}
		wireEntries = append(wireEntries, wireEntry{
			Path:  "",
			Mode:  r.Mode,
			ID:    r.ID,
			Stage: r.Stage,
			Flags: r.Flags,
			Stat:  r.Stat,
		})
	}

	for i, e := range delta.Added {
		if e.Flags.IntentToAdd || e.Flags.SkipWorktree {
			hasExtended = true
		}
		if e.Mode == object.ModeDir {
			if !opts.AllowSparseDirs {
				return nil, &index.InvalidEntryError{
					Path:   e.Path,
					Reason: "sparse directory entry 040000 cannot be written without expansion",
				}
			}
			hasSparseDirEntries = true
		}
		if err := index.ValidateEntry(e, format, opts.AllowSparseDirs, nil); err != nil {
			return nil, err
		}
		if i > 0 && index.CompareEntryKey(delta.Added[i-1].Path, delta.Added[i-1].Stage, e.Path, e.Stage) >= 0 {
			return nil, &index.InvalidEntryError{
				Path:   e.Path,
				Stage:  e.Stage,
				Reason: "added entries in split delta must be in strict canonical order",
			}
		}
		wireEntries = append(wireEntries, wireEntry{
			Path:  e.Path,
			Mode:  e.Mode,
			ID:    e.ID,
			Stage: e.Stage,
			Flags: e.Flags,
			Stat:  e.Stat,
		})
	}

	version := resolveEncodedVersion(reqVersion, hasExtended)
	var reuc []index.ResolveUndoEntry
	if !opts.OmitResolveUndo {
		reuc = delta.ResolveUndo
	}
	var ct *index.CacheTree
	if opts.WriteCacheTree {
		ct = index.PruneInvalidCacheTree(delta.CacheTree)
	}
	emitSparse := opts.AllowSparseDirs && (delta.SparseDirs || hasSparseDirEntries)
	linkCopy := CloneLinkExtension(delta.Link)
	var customExts []index.CustomExtension
	if !opts.OmitCustomExtensions {
		customExts = delta.CustomExtensions
	}

	return encodeWireRecord(format, version, wireEntries, &linkCopy, ct, reuc, emitSparse, mergeCustomAndExtraExtensions(customExts, opts.ExtraExtensions), opts.SkipHash, opts.newRawHasher)
}

// EncodeSplitDelta computes the differential [*SplitDelta] from shared to full
// via [DiffSplit] and encodes it into `DIRC` wire bytes referencing sharedID.
func EncodeSplitDelta(shared *index.Index, full *index.Index, sharedID object.ID, opts EncodeOptions) ([]byte, error) {
	if shared == nil || full == nil {
		return nil, &index.InvalidEntryError{Reason: "nil index in EncodeSplitDelta"}
	}
	if isZeroID(sharedID) {
		return nil, &index.InvalidEntryError{Reason: "zero shared digest in EncodeSplitDelta"}
	}
	if shared.SkipHash() || (!isZeroID(shared.Checksum()) && shared.Checksum() != sharedID) {
		return nil, &index.InvalidEntryError{
			Reason: fmt.Sprintf("shared index digest mismatch in EncodeSplitDelta: sharedID=%s checksum=%s skipHash=%v", sharedID, shared.Checksum(), shared.SkipHash()),
		}
	}
	if !opts.AllowSparseDirs {
		for _, e := range full.Entries() {
			if e.Mode == object.ModeDir {
				return nil, &index.InvalidEntryError{
					Path:   e.Path,
					Reason: "sparse directory entry 040000 cannot be written without expansion",
				}
			}
		}
	}
	delta, err := DiffSplit(shared, full, sharedID)
	if err != nil {
		return nil, err
	}
	delta.SkipHash = opts.SkipHash
	delta.SparseDirs = opts.AllowSparseDirs && full.HasSparseDirs()
	return EncodeSplit(delta, opts)
}

// Split encodes full into a complete immutable shared index byte slice (with
// trailer checksum computed and `TREE`/`REUC` omitted) and a fresh empty-delta
// local index byte slice whose `link` extension references sharedID while
// retaining `REUC` and optional `TREE`.
func Split(full *index.Index, opts EncodeOptions) (sharedID object.ID, sharedBytes []byte, localBytes []byte, err error) {
	if full == nil {
		return object.ID{}, nil, nil, &index.InvalidEntryError{Reason: "nil index in Split"}
	}
	format := full.Format()
	if !format.Valid() {
		return object.ID{}, nil, nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid index object format %v in Split", format),
			Err:    &object.InvalidIDError{Format: format},
		}
	}

	sharedBytes, err = Encode(full, EncodeOptions{
		Version:              opts.Version,
		SkipHash:             false,
		WriteCacheTree:       false,
		OmitResolveUndo:      true,
		OmitCustomExtensions: true,
		AllowSparseDirs:      opts.AllowSparseDirs,
	})
	if err != nil {
		return object.ID{}, nil, nil, err
	}

	rawLen := format.RawSize()
	sharedID, err = object.IDFromRawBytes(format, sharedBytes[len(sharedBytes)-rawLen:])
	if err != nil {
		return object.ID{}, nil, nil, &index.InvalidEntryError{
			Reason: "failed to parse shared index trailer digest",
			Err:    err,
		}
	}

	delta := &SplitDelta{
		Format:     format,
		Version:    full.StoredVersion(),
		SkipHash:   opts.SkipHash,
		SparseDirs: opts.AllowSparseDirs && full.HasSparseDirs(),
		Link: LinkExtension{
			SharedID:      sharedID,
			DeleteBitmap:  ewah.New(),
			ReplaceBitmap: ewah.New(),
		},
	}
	if !opts.OmitCustomExtensions {
		delta.CustomExtensions = full.Extensions()
	}
	if !opts.OmitResolveUndo {
		delta.ResolveUndo = full.ResolveUndo()
	}
	if opts.WriteCacheTree {
		delta.CacheTree = full.CacheTree()
	}

	localBytes, err = EncodeSplit(delta, opts)
	if err != nil {
		return object.ID{}, nil, nil, err
	}
	return sharedID, sharedBytes, localBytes, nil
}
