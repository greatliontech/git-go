// Package dirc implements the Git DIRC v2, v3, and v4 binary index wire codec,
// extension codecs (TREE, REUC, link, sdir, UNTR, FSMN, EOIE, IEOT), and
// split-index delta encoding and reconstruction.
//
// DIRC trailer checksums are computed and verified through
// [object.NewRawHasher] rather than crypto/sha1. Routing SHA-1 trailer hashing
// through Git's SHA-1DC implementation keeps SHA-1 index encoding and decoding
// operational under GODEBUG=fips140=only (where crypto/sha1 fails at runtime)
// and detects shattered-prefix collisions uniformly: decoding wraps
// [*object.CollisionDetectedError] inside [*index.CorruptError], while encoding
// propagates [*object.CollisionDetectedError] directly.
package dirc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"slices"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/object"
)

type rawHasher interface {
	Write([]byte) (int, error)
	SumID() (object.ID, error)
}

func openRawHasher(format object.Format, override func(object.Format) (rawHasher, error)) (rawHasher, error) {
	if override != nil {
		return override(format)
	}
	return object.NewRawHasher(format)
}

func putStatParts(hdr24, tail12 []byte, st index.Stat) {
	binary.BigEndian.PutUint32(hdr24[0:4], st.CTimeSec)
	binary.BigEndian.PutUint32(hdr24[4:8], st.CTimeNsec)
	binary.BigEndian.PutUint32(hdr24[8:12], st.MTimeSec)
	binary.BigEndian.PutUint32(hdr24[12:16], st.MTimeNsec)
	binary.BigEndian.PutUint32(hdr24[16:20], st.Dev)
	binary.BigEndian.PutUint32(hdr24[20:24], st.Ino)
	binary.BigEndian.PutUint32(tail12[0:4], st.UID)
	binary.BigEndian.PutUint32(tail12[4:8], st.GID)
	binary.BigEndian.PutUint32(tail12[8:12], st.Size)
}

func readStatParts(hdr24, tail12 []byte) index.Stat {
	return index.Stat{
		CTimeSec:  binary.BigEndian.Uint32(hdr24[0:4]),
		CTimeNsec: binary.BigEndian.Uint32(hdr24[4:8]),
		MTimeSec:  binary.BigEndian.Uint32(hdr24[8:12]),
		MTimeNsec: binary.BigEndian.Uint32(hdr24[12:16]),
		Dev:       binary.BigEndian.Uint32(hdr24[16:20]),
		Ino:       binary.BigEndian.Uint32(hdr24[20:24]),
		UID:       binary.BigEndian.Uint32(tail12[0:4]),
		GID:       binary.BigEndian.Uint32(tail12[4:8]),
		Size:      binary.BigEndian.Uint32(tail12[8:12]),
	}
}

var dircMagic = [4]byte{'D', 'I', 'R', 'C'}

const (
	dircHeaderBytes   = 12
	ondiskFixedPrefix = 40 // 10 * uint32 (ctime, mtime, dev, ino, mode, uid, gid, size)

	flagAssumeValid = 0x8000
	flagExtended    = 0x4000
	flagStageShift  = 12
	flagStageMask   = 0x3000
	flagNameMask    = 0x0FFF

	extFlagSkipWorktree = 0x4000
	extFlagIntentToAdd  = 0x2000
	extFlagAllowedMask  = extFlagSkipWorktree | extFlagIntentToAdd
)

// DecodeOptions configures [Decode], [DecodeSplit], and [DecodeDetailed].
type DecodeOptions struct {
	Format                object.Format
	File                  string
	Validator             index.EntryValidator
	ExtensionDecoders     map[ExtensionSignature]ExtensionDecoder
	RetainUnknownOptional bool
	newRawHasher          func(object.Format) (rawHasher, error)
}

// DefaultDecodeOptions returns standard [DecodeOptions].
func DefaultDecodeOptions() DecodeOptions {
	return DecodeOptions{}
}

// EncodeOptions configures [Encode], [EncodeSplit], [EncodeSplitDelta], and [Split].
type EncodeOptions struct {
	Version              uint32
	SkipHash             bool
	WriteCacheTree       bool
	OmitResolveUndo      bool
	OmitCustomExtensions bool
	AllowSparseDirs      bool
	ExtraExtensions      []Extension
	newRawHasher         func(object.Format) (rawHasher, error)
}

// DefaultEncodeOptions returns standard [EncodeOptions].
func DefaultEncodeOptions() EncodeOptions {
	return EncodeOptions{}
}

// Decoded holds the parsed result of [DecodeDetailed]. Exactly one of Index
// (for a standalone index or a `link` extension with a zero shared digest) or
// Split (for a split-index delta requiring a shared base index) is non-nil.
type Decoded struct {
	Index      *index.Index
	Split      *SplitDelta
	Extensions []Extension
}

type wireEntry = index.Entry

// DecodeDetailed parses a `DIRC` v2, v3, or v4 index file byte slice into its
// standalone [*index.Index] or differential [*SplitDelta] representation along
// with any decoded derived or retained optional extensions.
func DecodeDetailed(data []byte, opts DecodeOptions) (*Decoded, error) {
	format := opts.Format
	if !format.Valid() {
		return nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", format),
			Err:    &object.InvalidIDError{Format: format},
		}
	}
	rawLen := format.RawSize()
	if len(data) < dircHeaderBytes+rawLen {
		return nil, &index.CorruptError{
			File:   opts.File,
			Offset: 0,
			Reason: fmt.Sprintf("index file too short (%d bytes)", len(data)),
		}
	}
	if !bytes.Equal(data[0:4], dircMagic[:]) {
		return nil, &index.CorruptError{
			File:   opts.File,
			Offset: 0,
			Reason: fmt.Sprintf("bad index signature %q", string(data[0:4])),
		}
	}
	version := binary.BigEndian.Uint32(data[4:8])
	if version < 2 || version > 4 {
		return nil, &index.CorruptError{
			File:   opts.File,
			Offset: 4,
			Reason: fmt.Sprintf("unsupported index version %d", version),
		}
	}
	entryCount := binary.BigEndian.Uint32(data[8:12])

	// Verify trailer checksum.
	trailerOffset := len(data) - rawLen
	trailer := data[trailerOffset:]
	body := data[:trailerOffset]
	allZeroTrailer := true
	for _, b := range trailer {
		if b != 0 {
			allZeroTrailer = false
			break
		}
	}

	var checksum object.ID
	if !allZeroTrailer {
		h, err := openRawHasher(format, opts.newRawHasher)
		if err != nil {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: int64(trailerOffset),
				Reason: "index trailer checksum error",
				Err:    err,
			}
		}
		_, _ = h.Write(body)
		gotSum, err := h.SumID()
		if err != nil {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: int64(trailerOffset),
				Reason: "index trailer checksum error",
				Err:    err,
			}
		}
		var sumRaw [object.SHA256RawSize]byte
		if !bytes.Equal(gotSum.AppendRawBytes(sumRaw[:0]), trailer) {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: int64(trailerOffset),
				Reason: "index trailer checksum mismatch",
			}
		}
		checksum = gotSum
	}

	minEntryBytes := ondiskFixedPrefix + rawLen + 2 + 1
	if uint64(entryCount) > uint64(len(body)-dircHeaderBytes)/uint64(minEntryBytes) {
		return nil, &index.CorruptError{
			File:   opts.File,
			Offset: 8,
			Reason: fmt.Sprintf("entry count %d exceeds index size", entryCount),
		}
	}

	rawEntries := make([]index.Entry, 0, int(entryCount))
	rawOffsets := make([]int64, 0, int(entryCount))
	pos := dircHeaderBytes
	var prevPath string

	for i := range int(entryCount) {
		entryOffset := int64(pos)
		if pos+ondiskFixedPrefix+rawLen+2 > len(body) {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: entryOffset,
				Reason: fmt.Sprintf("truncated index entry %d", i),
			}
		}

		st := readStatParts(body[pos:pos+24], body[pos+28:pos+40])
		modeWord := binary.BigEndian.Uint32(body[pos+24 : pos+28])
		mode := object.Mode(modeWord)

		rawOID := body[pos+ondiskFixedPrefix : pos+ondiskFixedPrefix+rawLen]
		allZeroOID := true
		for _, b := range rawOID {
			if b != 0 {
				allZeroOID = false
				break
			}
		}
		if allZeroOID {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: entryOffset + ondiskFixedPrefix,
				Reason: "zero object ID in index entry",
			}
		}
		oid, err := object.IDFromRawBytes(format, rawOID)
		if err != nil {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: entryOffset + ondiskFixedPrefix,
				Reason: "invalid object ID in index entry",
				Err:    err,
			}
		}

		flagsPos := pos + ondiskFixedPrefix + rawLen
		flags16 := binary.BigEndian.Uint16(body[flagsPos : flagsPos+2])
		assumeValid := (flags16 & flagAssumeValid) != 0
		hasExtended := (flags16 & flagExtended) != 0
		stage := index.Stage((flags16 & flagStageMask) >> flagStageShift)
		nameLenField := int(flags16 & flagNameMask)

		var skipWorktree, intentToAdd bool
		namePos := flagsPos + 2
		if hasExtended {
			if version == 2 {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: int64(flagsPos),
					Reason: "extended flags present in version 2 index",
				}
			}
			if namePos+2 > len(body) {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Reason: "truncated extended flags",
				}
			}
			extFlags16 := binary.BigEndian.Uint16(body[namePos : namePos+2])
			if (extFlags16 &^ extFlagAllowedMask) != 0 {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: int64(namePos),
					Reason: fmt.Sprintf("unsupported extended flags 0x%04x", extFlags16),
				}
			}
			skipWorktree = (extFlags16 & extFlagSkipWorktree) != 0
			intentToAdd = (extFlags16 & extFlagIntentToAdd) != 0
			namePos += 2
		}

		var path string
		if version == 4 {
			pos = namePos
			stripLen, err := decodeIndexVarint(body, &pos)
			if err != nil {
				return nil, attachCorruptFile(err, opts.File)
			}
			if stripLen > uint64(len(prevPath)) {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Path:   prevPath,
					Reason: fmt.Sprintf("version 4 strip length %d exceeds previous path length %d", stripLen, len(prevPath)),
				}
			}
			copyLen := len(prevPath) - int(stripLen)
			nul := bytes.IndexByte(body[pos:], 0)
			if nul < 0 {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Reason: "unterminated version 4 entry path",
				}
			}
			suffixBytes := body[pos : pos+nul]
			if copyLen == 0 {
				path = string(suffixBytes)
			} else {
				var pathBuf [256]byte
				b := append(pathBuf[:0], prevPath[:copyLen]...)
				b = append(b, suffixBytes...)
				path = string(b)
			}
			pos += nul + 1
			prevPath = path
		} else {
			nul := bytes.IndexByte(body[namePos:], 0)
			if nul < 0 {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Reason: "unterminated entry path",
				}
			}
			path = string(body[namePos : namePos+nul])
			unpaddedSize := (namePos - int(entryOffset)) + len(path)
			paddedSize := (unpaddedSize + 8) &^ 7
			if int(entryOffset)+paddedSize > len(body) {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Path:   path,
					Reason: "truncated entry alignment padding",
				}
			}
			for padIdx := namePos + len(path); padIdx < int(entryOffset)+paddedSize; padIdx++ {
				if body[padIdx] != 0 {
					return nil, &index.CorruptError{
						File:   opts.File,
						Offset: int64(padIdx),
						Path:   path,
						Reason: "non-zero byte in entry alignment padding",
					}
				}
			}
			pos = int(entryOffset) + paddedSize
		}

		if nameLenField < flagNameMask {
			if len(path) != nameLenField {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Path:   path,
					Reason: fmt.Sprintf("entry flags name length %d does not match path length %d", nameLenField, len(path)),
				}
			}
		} else if len(path) < flagNameMask {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: entryOffset,
				Path:   path,
				Reason: fmt.Sprintf("saturated 0xFFF name length on path of length %d", len(path)),
			}
		}

		if intentToAdd && stage.IsConflict() {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: entryOffset,
				Path:   path,
				Reason: fmt.Sprintf("intent-to-add flag is invalid at conflict stage %d", stage),
			}
		}

		if index.ValidateEntryMode(mode, true) != nil {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: entryOffset + 24,
				Path:   path,
				Reason: fmt.Sprintf("invalid index entry mode %06o", modeWord),
			}
		}

		rawEntries = append(rawEntries, index.Entry{
			Path:  path,
			Mode:  mode,
			ID:    oid,
			Stage: stage,
			Flags: index.Flags{
				AssumeValid:  assumeValid,
				IntentToAdd:  intentToAdd,
				SkipWorktree: skipWorktree,
			},
			Stat: st,
		})
		rawOffsets = append(rawOffsets, entryOffset)
	}

	var (
		cacheTree         *index.CacheTree
		resolveUndo       []index.ResolveUndoEntry
		splitLink         *LinkExtension
		sparseDirs        bool
		extensions        []Extension
		decodedCustomExts []index.CustomExtension
	)

	// Decode extensions.
	for pos < len(body) {
		extOffset := int64(pos)
		if pos+8 > len(body) {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: extOffset,
				Reason: "truncated extension header",
			}
		}
		sig := ExtensionSignature(binary.BigEndian.Uint32(body[pos : pos+4]))
		extSize := binary.BigEndian.Uint32(body[pos+4 : pos+8])
		pos += 8
		if uint64(len(body)-pos) < uint64(extSize) {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: extOffset,
				Reason: fmt.Sprintf("truncated %q extension payload (need %d bytes, have %d)", sig.String(), extSize, len(body)-pos),
			}
		}
		payload := body[pos : pos+int(extSize)]
		pos += int(extSize)

		if opts.ExtensionDecoders != nil {
			if dec, ok := opts.ExtensionDecoders[sig]; ok && dec != nil {
				if fn, isFn := dec.(ExtensionDecoderFunc); !isFn || fn != nil {
					ext, err := dec.DecodeExtension(sig, payload, format)
					if err != nil {
						return nil, attachCorruptFile(err, opts.File)
					}
					extensions = append(extensions, ext)
					if ext != nil && !index.IsReservedExtensionSignature(sig.Bytes()) {
						encPayload, encErr := ext.EncodeExtension(format)
						if encErr != nil {
							return nil, attachCorruptFile(encErr, opts.File)
						}
						decodedCustomExts = append(decodedCustomExts, index.CustomExtension{
							Signature: sig.Bytes(),
							Payload:   encPayload,
						})
					}
					continue
				}
			}
		}

		switch sig {
		case SigTree:
			if len(payload) > 0 {
				ct, err := DecodeCacheTree(payload, format)
				if err != nil {
					return nil, &index.CorruptError{
						File:   opts.File,
						Offset: extOffset + 8,
						Reason: "corrupt TREE extension",
						Err:    err,
					}
				}
				cacheTree = ct
			}
		case SigResolveUndo:
			reuc, err := DecodeResolveUndo(payload, format)
			if err != nil {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: extOffset + 8,
					Reason: "corrupt REUC extension",
					Err:    err,
				}
			}
			if opts.Validator != nil {
				for _, r := range reuc {
					for stIdx, st := range r.Stages {
						if st.Mode == 0 {
							continue
						}
						if err := opts.Validator.ValidateEntry(r.Path, st.Mode, index.Stage(stIdx+1)); err != nil {
							return nil, &index.CorruptError{
								File:   opts.File,
								Offset: extOffset + 8,
								Path:   r.Path,
								Reason: "REUC entry rejected by validator",
								Err:    err,
							}
						}
					}
				}
			}
			resolveUndo = reuc
		case SigLink:
			link, err := DecodeLinkExtension(payload, format, extOffset)
			if err != nil {
				return nil, attachCorruptFile(err, opts.File)
			}
			splitLink = &link
		case SigSparseDirs:
			if _, err := DecodeSparseDirExtension(payload, extOffset); err != nil {
				return nil, attachCorruptFile(err, opts.File)
			}
			sparseDirs = true
		case SigUntracked:
			untr, err := DecodeUntrackedCache(payload, format, extOffset)
			if err != nil {
				return nil, attachCorruptFile(err, opts.File)
			}
			extensions = append(extensions, untr)
		case SigFSMonitor:
			fsmn, err := DecodeFSMonitor(payload, extOffset)
			if err != nil {
				return nil, attachCorruptFile(err, opts.File)
			}
			extensions = append(extensions, fsmn)
		case SigEndOfIndexEntries:
			eoie, err := DecodeEndOfIndexEntries(payload, format, extOffset)
			if err != nil {
				return nil, attachCorruptFile(err, opts.File)
			}
			extensions = append(extensions, eoie)
		case SigIndexEntryOffsetTable:
			ieot, err := DecodeIndexEntryOffsetTable(payload, extOffset)
			if err != nil {
				return nil, attachCorruptFile(err, opts.File)
			}
			extensions = append(extensions, ieot)
		default:
			if !sig.IsOptional() {
				return nil, &index.UnknownExtensionError{
					Signature: sig.Bytes(),
					Offset:    extOffset,
				}
			}
			if opts.RetainUnknownOptional {
				extensions = append(extensions, RawExtension{
					Sig:     sig,
					Payload: slices.Clone(payload),
				})
			}
		}
	}

	// Non-zero split-index link returns a SplitDelta with typed ReplacementEntry
	// values and validated Added entries.
	if splitLink != nil && !isZeroID(splitLink.SharedID) {
		repCount := splitLink.ReplaceBitmap.Popcount()
		if repCount > len(rawEntries) {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: dircHeaderBytes,
				Reason: fmt.Sprintf("split-index replace count %d exceeds entry count %d", repCount, len(rawEntries)),
			}
		}
		replacements := make([]ReplacementEntry, repCount)
		for i := range repCount {
			e := rawEntries[i]
			entryOffset := rawOffsets[i]
			if e.Path != "" {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Path:   e.Path,
					Reason: fmt.Sprintf("split-index replacement entry %d must have empty path", i),
				}
			}
			if index.ValidateEntryMode(e.Mode, false) != nil {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Reason: fmt.Sprintf("invalid mode %06o on replacement entry", e.Mode),
				}
			}
			if !e.Stage.Valid() {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Reason: fmt.Sprintf("invalid stage %d on replacement entry", e.Stage),
				}
			}
			if e.Flags.IntentToAdd && e.Stage != index.StageMerged {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: entryOffset,
					Reason: fmt.Sprintf("intent-to-add flag is invalid at conflict stage %d", e.Stage),
				}
			}
			replacements[i] = ReplacementEntry{
				Mode:  e.Mode,
				ID:    e.ID,
				Stage: e.Stage,
				Flags: e.Flags,
				Stat:  e.Stat,
			}
		}

		addedEntries := rawEntries[repCount:]
		addedOffsets := rawOffsets[repCount:]
		validatedAddedIdx, err := index.NewFromOrderedEntriesWithOptions(format, addedEntries, index.OrderedOptions{
			Version:         version,
			File:            opts.File,
			EntryOffsets:    addedOffsets,
			AllowSparseDirs: sparseDirs,
			Validator:       opts.Validator,
		})
		if err != nil {
			return nil, err
		}

		delta := &SplitDelta{
			Format:           format,
			Version:          version,
			SkipHash:         allZeroTrailer,
			Checksum:         checksum,
			SparseDirs:       sparseDirs,
			Link:             CloneLinkExtension(*splitLink),
			Replacements:     replacements,
			Added:            validatedAddedIdx.Entries(),
			ResolveUndo:      resolveUndo,
			CacheTree:        cacheTree,
			CustomExtensions: decodedCustomExts,
			Extensions:       slices.Clone(extensions),
		}
		return &Decoded{
			Split:      delta,
			Extensions: extensions,
		}, nil
	}

	// Zero shared digest in link extension means no shared-index dependency.
	if splitLink != nil && isZeroID(splitLink.SharedID) {
		if splitLink.DeleteBitmap.Popcount() > 0 || splitLink.ReplaceBitmap.Popcount() > 0 {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: dircHeaderBytes,
				Reason: "non-empty delete or replace bitmap with zero shared digest in link extension",
			}
		}
		for i, e := range rawEntries {
			if e.Path == "" {
				return nil, &index.CorruptError{
					File:   opts.File,
					Offset: rawOffsets[i],
					Reason: "nameless replacement entry with zero shared digest in link extension",
				}
			}
		}
	}

	idx, err := index.NewFromOrderedEntriesWithOptions(format, rawEntries, index.OrderedOptions{
		Version:         version,
		File:            opts.File,
		EntryOffsets:    rawOffsets,
		AllowSparseDirs: sparseDirs,
		Validator:       opts.Validator,
	})
	if err != nil {
		return nil, err
	}
	idx.SetSkipHash(allZeroTrailer)
	idx.SetChecksum(checksum)
	if cacheTree != nil {
		idx.SetCacheTree(cacheTree)
	}
	if len(resolveUndo) > 0 {
		if err := idx.SetResolveUndo(resolveUndo); err != nil {
			return nil, &index.CorruptError{
				File:   opts.File,
				Offset: dircHeaderBytes,
				Reason: err.Error(),
				Err:    err,
			}
		}
	}
	idx.SetSparseDirs(sparseDirs)
	for _, ce := range decodedCustomExts {
		_ = idx.SetExtension(ce.Signature, ce.Payload)
	}

	return &Decoded{
		Index:      idx,
		Extensions: extensions,
	}, nil
}

// DecodeSplit parses data and returns either a standalone [*index.Index] (when
// no non-zero `link` extension is present) or a [*SplitDelta] requiring
// reconstruction against a shared base index via [MergeSplit].
func DecodeSplit(data []byte, opts DecodeOptions) (*index.Index, *SplitDelta, error) {
	res, err := DecodeDetailed(data, opts)
	if err != nil {
		return nil, nil, err
	}
	return res.Index, res.Split, nil
}

// Decode parses a standalone `DIRC` v2, v3, or v4 index byte slice into an
// [*index.Index]. If data carries a `link` extension referencing a non-zero
// shared base digest, Decode returns an [*index.CorruptError] directing the
// caller to use [DecodeSplit] and [MergeSplit].
func Decode(data []byte, opts DecodeOptions) (*index.Index, error) {
	res, err := DecodeDetailed(data, opts)
	if err != nil {
		return nil, err
	}
	if res.Split != nil {
		return nil, &index.CorruptError{
			File:   opts.File,
			Offset: dircHeaderBytes,
			Reason: fmt.Sprintf("split index requires shared base %s; use DecodeSplit and MergeSplit", res.Split.Link.SharedID),
		}
	}
	return res.Index, nil
}

func attachCorruptFile(err error, file string) error {
	if file == "" || err == nil {
		return err
	}
	if ce, ok := err.(*index.CorruptError); ok && ce.File == "" {
		cp := *ce
		cp.File = file
		return &cp
	}
	return err
}

// Encode serializes idx into `DIRC` v2, v3, or v4 binary wire format.
func Encode(idx *index.Index, opts EncodeOptions) ([]byte, error) {
	if idx == nil {
		return nil, &index.InvalidEntryError{Reason: "nil index in Encode"}
	}
	format := idx.Format()
	if !format.Valid() {
		return nil, &index.InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid index object format %v", format),
			Err:    &object.InvalidIDError{Format: format},
		}
	}

	reqVersion := opts.Version
	if reqVersion == 0 {
		reqVersion = idx.StoredVersion()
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

	entries := idx.Entries()
	hasExtended := false
	hasSparseDirEntries := false
	validator := idx.Validator()
	for _, e := range entries {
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
		if err := index.ValidateEntry(e, format, opts.AllowSparseDirs, validator); err != nil {
			return nil, err
		}
	}

	version := resolveEncodedVersion(reqVersion, hasExtended)
	var reuc []index.ResolveUndoEntry
	if !opts.OmitResolveUndo {
		reuc = idx.ResolveUndo()
	}
	var ct *index.CacheTree
	if opts.WriteCacheTree {
		ct = index.PruneInvalidCacheTree(idx.CacheTree())
	}
	emitSparse := opts.AllowSparseDirs && (idx.HasSparseDirs() || hasSparseDirEntries)
	var customExts []index.CustomExtension
	if !opts.OmitCustomExtensions {
		customExts = idx.Extensions()
	}

	return encodeWireRecord(format, version, entries, nil, ct, reuc, emitSparse, mergeCustomAndExtraExtensions(customExts, opts.ExtraExtensions), opts.SkipHash, opts.newRawHasher)
}

func mergeCustomAndExtraExtensions(custom []index.CustomExtension, extra []Extension) []Extension {
	if len(custom) == 0 {
		return extra
	}
	var overridden map[ExtensionSignature]bool
	if len(extra) > 0 {
		overridden = make(map[ExtensionSignature]bool, len(extra))
		for _, ext := range extra {
			if ext != nil {
				overridden[ext.Signature()] = true
			}
		}
	}
	out := make([]Extension, 0, len(custom)+len(extra))
	for _, c := range custom {
		if index.IsReservedExtensionSignature(c.Signature) {
			continue
		}
		sig := ExtensionSignatureFromBytes(c.Signature)
		if overridden[sig] {
			continue
		}
		out = append(out, RawExtension{Sig: sig, Payload: c.Payload})
	}
	out = append(out, extra...)
	return out
}

func resolveEncodedVersion(reqVersion uint32, hasExtended bool) uint32 {
	switch {
	case reqVersion == 4:
		return 4
	case hasExtended:
		return 3
	default:
		return 2
	}
}

func encodeWireRecord(
	format object.Format,
	version uint32,
	entriesToWrite []wireEntry,
	splitLink *LinkExtension,
	prunedCacheTree *index.CacheTree,
	resolveUndo []index.ResolveUndoEntry,
	emitSparseDirs bool,
	extraExtensions []Extension,
	skipHash bool,
	hasherOverride func(object.Format) (rawHasher, error),
) ([]byte, error) {
	if uint64(len(entriesToWrite)) > math.MaxUint32 {
		return nil, &index.InvalidEntryError{Reason: "entry count exceeds uint32"}
	}
	rawLen := format.RawSize()

	pathBytes := 0
	for i := range entriesToWrite {
		pathBytes += len(entriesToWrite[i].Path)
	}
	estCap := dircHeaderBytes + len(entriesToWrite)*(ondiskFixedPrefix+rawLen+10) + pathBytes + rawLen + 64
	out := make([]byte, 0, estCap)
	var hdr [dircHeaderBytes]byte
	copy(hdr[0:4], dircMagic[:])
	binary.BigEndian.PutUint32(hdr[4:8], version)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(entriesToWrite)))
	out = append(out, hdr[:]...)

	var prevPath string
	for _, e := range entriesToWrite {
		var prefix [ondiskFixedPrefix]byte
		putStatParts(prefix[0:24], prefix[28:40], e.Stat)
		binary.BigEndian.PutUint32(prefix[24:28], uint32(e.Mode))

		entryStart := len(out)
		out = append(out, prefix[:]...)
		out = e.ID.AppendRawBytes(out)

		var flags16 uint16
		if e.Flags.AssumeValid {
			flags16 |= flagAssumeValid
		}
		entryHasExt := e.Flags.SkipWorktree || e.Flags.IntentToAdd
		if entryHasExt {
			flags16 |= flagExtended
		}
		flags16 |= uint16(e.Stage&0x3) << flagStageShift
		if len(e.Path) >= flagNameMask {
			flags16 |= flagNameMask
		} else {
			flags16 |= uint16(len(e.Path))
		}
		var flagsBuf [2]byte
		binary.BigEndian.PutUint16(flagsBuf[:], flags16)
		out = append(out, flagsBuf[:]...)

		if entryHasExt {
			var ext16 uint16
			if e.Flags.SkipWorktree {
				ext16 |= extFlagSkipWorktree
			}
			if e.Flags.IntentToAdd {
				ext16 |= extFlagIntentToAdd
			}
			binary.BigEndian.PutUint16(flagsBuf[:], ext16)
			out = append(out, flagsBuf[:]...)
		}

		if version == 4 {
			common := 0
			maxCommon := min(len(prevPath), len(e.Path))
			for common < maxCommon && prevPath[common] == e.Path[common] {
				common++
			}
			toRemove := uint64(len(prevPath) - common)
			out = varint.Append(out, toRemove)
			out = append(out, e.Path[common:]...)
			out = append(out, 0)
			prevPath = e.Path
		} else {
			out = append(out, e.Path...)
			unpaddedLen := len(out) - entryStart
			paddedLen := (unpaddedLen + 8) &^ 7
			padCount := paddedLen - unpaddedLen
			var zeroPad [8]byte
			out = append(out, zeroPad[:padCount]...)
		}
	}

	appendExt := func(sig ExtensionSignature, payload []byte) error {
		if uint64(len(payload)) > math.MaxUint32 {
			return &index.InvalidEntryError{Reason: fmt.Sprintf("extension %q payload exceeds uint32", sig.String())}
		}
		var extHdr [8]byte
		binary.BigEndian.PutUint32(extHdr[0:4], uint32(sig))
		binary.BigEndian.PutUint32(extHdr[4:8], uint32(len(payload)))
		out = append(out, extHdr[:]...)
		out = append(out, payload...)
		return nil
	}

	if splitLink != nil {
		payload, err := splitLink.EncodeExtension(format)
		if err != nil {
			return nil, err
		}
		if err := appendExt(SigLink, payload); err != nil {
			return nil, err
		}
	}

	if prunedCacheTree != nil {
		payload, err := EncodeCacheTree(prunedCacheTree, format)
		if err != nil {
			return nil, err
		}
		if len(payload) > 0 {
			if err := appendExt(SigTree, payload); err != nil {
				return nil, err
			}
		}
	}

	if len(resolveUndo) > 0 {
		payload, err := EncodeResolveUndo(resolveUndo, format)
		if err != nil {
			return nil, err
		}
		if len(payload) > 0 {
			if err := appendExt(SigResolveUndo, payload); err != nil {
				return nil, err
			}
		}
	}

	if emitSparseDirs {
		if err := appendExt(SigSparseDirs, nil); err != nil {
			return nil, err
		}
	}

	for _, ext := range extraExtensions {
		if ext == nil {
			continue
		}
		payload, err := ext.EncodeExtension(format)
		if err != nil {
			return nil, err
		}
		if err := appendExt(ext.Signature(), payload); err != nil {
			return nil, err
		}
	}

	if skipHash {
		out = append(out, make([]byte, rawLen)...)
	} else {
		h, err := openRawHasher(format, hasherOverride)
		if err != nil {
			return nil, err
		}
		_, _ = h.Write(out)
		sumID, err := h.SumID()
		if err != nil {
			return nil, err
		}
		out = sumID.AppendRawBytes(out)
	}
	return out, nil
}
