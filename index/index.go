// Package index models Git's in-memory staging area, conflict stages,
// cache-tree metadata, stat freshness checks, and index storage contracts.
// Callers can construct and mutate an [Index] directly in memory or persist it
// through a [Store] without coupling to on-disk file formats. Binary DIRC and
// split-index encoding lives in index/dirc, concrete index stores live in
// stores/index/mem and stores/index/file, and higher-level working-tree staging
// operations live in package worktree.
//
// # Start Here
//
//   - [Index], [New], and [NewWithOptions]: create and manipulate canonically
//     ordered staging entries, resolve-undo records ([ResolveUndoEntry]), and
//     cache trees ([CacheTree]).
//   - [Entry], [Stage], [Flags], and [Stat]: represent staged paths, conflict
//     stages 0 through 3, intent-to-add and skip-worktree flags, and cached
//     filesystem metadata.
//   - [Index.Set], [Index.Remove], [Index.Resolve], [Index.LoadTree], and
//     [Index.BuildTree]: stage or remove entries, resolve conflicts, populate
//     from a tree, and build a Git tree from the index.
//   - [CompareStat], [Refresh], and [ExpandSparse]: compare working-tree stat
//     observations against cached entries, refresh clean metadata, and expand
//     sparse-directory entries.
//   - [Store], [Reader], [Replacer], [Locker], [WrapValidator], and
//     [WrapSparse]: narrow index persistence contracts and decorators for path
//     admission and sparse expansion.
package index

import (
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// Options configures a new [*Index].
type Options struct {
	Version   uint32
	Validator EntryValidator
}

// DefaultOptions returns standard [Options].
func DefaultOptions() Options {
	return Options{}
}

// OrderedOptions configures [NewFromOrderedEntriesWithOptions].
type OrderedOptions struct {
	Version         uint32
	File            string
	EntryOffsets    []int64
	AllowSparseDirs bool
	Validator       EntryValidator
}

// DefaultOrderedOptions returns standard [OrderedOptions].
func DefaultOrderedOptions() OrderedOptions {
	return OrderedOptions{}
}

// SetOptions configures [Index.SetWithOptions].
type SetOptions struct {
	ReplaceDirectoryFile bool
	KeepStat             bool
	AllowSparseDir       bool
}

// DefaultSetOptions returns standard [SetOptions].
func DefaultSetOptions() SetOptions {
	return SetOptions{}
}

// MutationResult reports the paths affected by an index mutation.
type MutationResult struct {
	Added   []string
	Updated []string
	Removed []string
	Skipped []string
}

// Index is a mutable in-memory Git index holding canonically ordered entries,
// resolve-undo records (`REUC`), and an optional cache-tree (`TREE`).
type Index struct {
	format           object.Format
	version          uint32
	validator        EntryValidator
	entries          []Entry
	resolveUndo      []ResolveUndoEntry
	cacheTree        *CacheTree
	customExtensions []CustomExtension
	skipHash         bool
	checksum         object.ID
	sparseDirs       bool
}

// New returns a new empty [*Index] for format, panicking if format is not a
// valid [object.Format] ([object.SHA1] or [object.SHA256]).
func New(format object.Format) *Index {
	if !format.Valid() {
		panic(fmt.Sprintf("index: invalid object.Format %v in New is misuse", format))
	}
	return &Index{
		format:  format,
		version: 2,
	}
}

// NewWithOptions returns a new empty [*Index] configured with opts. Returns
// [ErrInvalidOption] if format is invalid or opts.Version is non-zero and
// outside 2..4.
func NewWithOptions(format object.Format, opts Options) (*Index, error) {
	if !format.Valid() {
		return nil, &InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", format),
			Err:    &object.InvalidIDError{Format: format},
		}
	}
	version := opts.Version
	if version == 0 {
		version = 2
	} else if version < 2 || version > 4 {
		return nil, &InvalidOptionError{
			Field:  "Version",
			Reason: fmt.Sprintf("unsupported index version %d (must be 2, 3, or 4)", version),
		}
	}
	return &Index{
		format:    format,
		version:   version,
		validator: opts.Validator,
	}, nil
}

// NewFromOrderedEntries constructs a validated [*Index] from pre-ordered
// entries, verifying per-entry invariants, strict canonical `(path, stage)`
// ordering, stage-0 vs. conflict-stage exclusivity, and within-stage
// directory/file prefix exclusivity.
func NewFromOrderedEntries(
	format object.Format,
	version uint32,
	entries []Entry,
	allowSparseDirs bool,
	validator EntryValidator,
) (*Index, error) {
	return NewFromOrderedEntriesWithOptions(format, entries, OrderedOptions{
		Version:         version,
		AllowSparseDirs: allowSparseDirs,
		Validator:       validator,
	})
}

// NewFromOrderedEntriesWithOptions constructs a validated [*Index] from
// pre-ordered entries in a single pass, attaching opts.File and per-entry wire
// offsets from opts.EntryOffsets (or -1 when omitted) to any [*CorruptError].
func NewFromOrderedEntriesWithOptions(format object.Format, entries []Entry, opts OrderedOptions) (*Index, error) {
	if !format.Valid() {
		return nil, &InvalidOptionError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", format),
			Err:    &object.InvalidIDError{Format: format},
		}
	}
	version := opts.Version
	if version == 0 {
		version = 2
	} else if version < 2 || version > 4 {
		return nil, &InvalidOptionError{
			Field:  "Version",
			Reason: fmt.Sprintf("unsupported index version %d (must be 2, 3, or 4)", version),
		}
	}

	cloned := make([]Entry, len(entries))
	var verifiedDir [4]string
	lookupPriorStageEntry := func(limit int, cand string, stage Stage) (string, bool) {
		lo, hi := 0, limit
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			c := CompareEntryKey(cloned[mid].Path, cloned[mid].Stage, cand, stage)
			if c < 0 {
				lo = mid + 1
			} else if c > 0 {
				hi = mid
			} else {
				return cloned[mid].Path, true
			}
		}
		return "", false
	}

	for i, e := range entries {
		offset := int64(-1)
		if i < len(opts.EntryOffsets) {
			offset = opts.EntryOffsets[i]
		}
		if err := ValidateEntry(e, format, opts.AllowSparseDirs, opts.Validator); err != nil {
			return nil, &CorruptError{
				File:   opts.File,
				Path:   e.Path,
				Offset: offset,
				Reason: err.Error(),
				Err:    err,
			}
		}
		if i > 0 {
			prev := cloned[i-1]
			cmp := CompareEntryKey(prev.Path, prev.Stage, e.Path, e.Stage)
			if cmp > 0 {
				return nil, &CorruptError{
					File:   opts.File,
					Path:   e.Path,
					Offset: offset,
					Reason: fmt.Sprintf("entries out of order: %q (stage %d) after %q (stage %d)", e.Path, e.Stage, prev.Path, prev.Stage),
				}
			}
			if cmp == 0 {
				return nil, &CorruptError{
					File:   opts.File,
					Path:   e.Path,
					Offset: offset,
					Reason: fmt.Sprintf("duplicate stage %d for path %q", e.Stage, e.Path),
				}
			}
			if prev.Path == e.Path && prev.Stage == StageMerged {
				return nil, &CorruptError{
					File:   opts.File,
					Path:   e.Path,
					Offset: offset,
					Reason: fmt.Sprintf("path %q present at both stage 0 and conflict stage %d", e.Path, e.Stage),
				}
			}
		}

		normPath := strings.TrimSuffix(e.Path, "/")
		if e.Path != normPath {
			if prevPath, exists := lookupPriorStageEntry(i, normPath, e.Stage); exists {
				return nil, &CorruptError{
					File:   opts.File,
					Path:   e.Path,
					Offset: offset,
					Reason: fmt.Sprintf("file/directory conflict at stage %d between %q and %q", e.Stage, prevPath, e.Path),
				}
			}
		}
		if lastSlash := strings.LastIndexByte(normPath, '/'); lastSlash >= 0 {
			dirWithSlash := normPath[:lastSlash+1]
			if dirWithSlash != verifiedDir[e.Stage] {
				for idxSlash := strings.IndexByte(normPath, '/'); idxSlash >= 0; {
					if existing, exists := lookupPriorStageEntry(i, normPath[:idxSlash], e.Stage); exists {
						return nil, &CorruptError{
							File:   opts.File,
							Path:   e.Path,
							Offset: offset,
							Reason: fmt.Sprintf("file/directory conflict at stage %d between %q and %q", e.Stage, existing, e.Path),
						}
					}
					if existing, exists := lookupPriorStageEntry(i, normPath[:idxSlash+1], e.Stage); exists {
						return nil, &CorruptError{
							File:   opts.File,
							Path:   e.Path,
							Offset: offset,
							Reason: fmt.Sprintf("file/directory conflict at stage %d between %q and %q", e.Stage, existing, e.Path),
						}
					}
					next := strings.IndexByte(normPath[idxSlash+1:], '/')
					if next < 0 {
						break
					}
					idxSlash += 1 + next
				}
				verifiedDir[e.Stage] = dirWithSlash
			}
		}
		cloned[i] = e
	}

	return &Index{
		format:     format,
		version:    version,
		validator:  opts.Validator,
		entries:    cloned,
		sparseDirs: opts.AllowSparseDirs,
	}, nil
}

// Format returns the index's object hash format, or [object.FormatUnset] when
// idx is nil or zero-initialized.
func (idx *Index) Format() object.Format {
	if idx == nil {
		return object.FormatUnset
	}
	return idx.format
}

// StoredVersion returns the explicit index format version stored on idx (2, 3,
// or 4, defaulting to 2 when idx is nil or unset) without promoting version 2
// to 3 for extended entry flags.
func (idx *Index) StoredVersion() uint32 {
	if idx == nil || idx.version < 2 || idx.version > 4 {
		return 2
	}
	return idx.version
}

// Version returns the effective index format version (2, 3, or 4), promoting
// version 2 to 3 if any entry carries extended flags (`IntentToAdd` or
// `SkipWorktree`).
func (idx *Index) Version() uint32 {
	if idx == nil {
		return 2
	}
	v := idx.StoredVersion()
	if v == 2 && idx.hasExtendedFlags() {
		return 3
	}
	return v
}

func (idx *Index) hasExtendedFlags() bool {
	for _, e := range idx.entries {
		if e.Flags.IntentToAdd || e.Flags.SkipWorktree {
			return true
		}
	}
	return false
}

// SetVersion sets the preferred index format version (2, 3, or 4).
func (idx *Index) SetVersion(version uint32) error {
	if version < 2 || version > 4 {
		return &InvalidOptionError{
			Field:  "Version",
			Reason: fmt.Sprintf("unsupported index version %d (must be 2, 3, or 4)", version),
		}
	}
	idx.version = version
	return nil
}

// SkipHash reports whether the index was read with an all-zero trailer or
// configured to skip trailer hashing.
func (idx *Index) SkipHash() bool {
	if idx == nil {
		return false
	}
	return idx.skipHash
}

// SetSkipHash sets whether the index trailer checksum was skipped.
func (idx *Index) SetSkipHash(skip bool) {
	if idx != nil {
		idx.skipHash = skip
	}
}

// SetChecksum sets the recorded trailer checksum of idx.
func (idx *Index) SetChecksum(id object.ID) {
	if idx != nil {
		idx.checksum = id
	}
}

// Validator returns the optional [EntryValidator] policy hook bound to idx.
func (idx *Index) Validator() EntryValidator {
	if idx == nil {
		return nil
	}
	return idx.validator
}

// SetValidator binds an optional [EntryValidator] policy hook to idx.
func (idx *Index) SetValidator(v EntryValidator) {
	if idx != nil {
		idx.validator = normalizeEntryValidator(v)
	}
}

// Checksum returns the trailer digest recorded on idx (or zero if unset).
func (idx *Index) Checksum() object.ID {
	if idx == nil {
		return object.ID{}
	}
	return idx.checksum
}

// Clone returns an independent deep copy of idx.
func (idx *Index) Clone() *Index {
	if idx == nil {
		return nil
	}
	return &Index{
		format:           idx.Format(),
		version:          idx.version,
		validator:        idx.validator,
		entries:          slices.Clone(idx.entries),
		resolveUndo:      slices.Clone(idx.resolveUndo),
		cacheTree:        CloneCacheTree(idx.cacheTree),
		customExtensions: cloneCustomExtensions(idx.customExtensions),
		skipHash:         idx.skipHash,
		checksum:         idx.checksum,
		sparseDirs:       idx.sparseDirs,
	}
}

// EntryCount returns the total number of entries in idx.
func (idx *Index) EntryCount() int {
	if idx == nil {
		return 0
	}
	return len(idx.entries)
}

// Entries returns a defensive copy of all index entries in canonical `(path,
// stage)` order.
func (idx *Index) Entries() []Entry {
	if idx == nil {
		return nil
	}
	return slices.Clone(idx.entries)
}

// Entry returns the settled stage-0 entry at path, if present.
func (idx *Index) Entry(path string) (Entry, bool) {
	return idx.EntryStage(path, StageMerged)
}

// EntryStage returns the entry at `(path, stage)`, if present.
func (idx *Index) EntryStage(path string, stage Stage) (Entry, bool) {
	if idx == nil {
		return Entry{}, false
	}
	pos, found := slices.BinarySearchFunc(idx.entries, Entry{Path: path, Stage: stage}, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	if !found {
		return Entry{}, false
	}
	return idx.entries[pos], true
}

// PathEntries returns all entries for path across stages 0..3 in ascending
// stage order.
func (idx *Index) PathEntries(path string) []Entry {
	if idx == nil {
		return nil
	}
	start, _ := slices.BinarySearchFunc(idx.entries, Entry{Path: path, Stage: StageMerged}, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	var out []Entry
	for i := start; i < len(idx.entries) && idx.entries[i].Path == path; i++ {
		out = append(out, idx.entries[i])
	}
	return out
}

// HasConflicts reports whether idx contains any conflicted entries (stages 1..3).
func (idx *Index) HasConflicts() bool {
	if idx == nil {
		return false
	}
	for _, e := range idx.entries {
		if e.Stage.IsConflict() {
			return true
		}
	}
	return false
}

// ConflictedPaths returns all distinct paths in idx that have entries at
// conflict stages 1..3, in sorted path order.
func (idx *Index) ConflictedPaths() []string {
	if idx == nil {
		return nil
	}
	var paths []string
	var last string
	for _, e := range idx.entries {
		if e.Stage.IsConflict() && e.Path != last {
			paths = append(paths, e.Path)
			last = e.Path
		}
	}
	return paths
}

// IsPathConflicted reports whether path currently holds conflict stages 1..3.
func (idx *Index) IsPathConflicted(path string) bool {
	for _, e := range idx.PathEntries(path) {
		if e.Stage.IsConflict() {
			return true
		}
	}
	return false
}

// ResolveUndo returns a defensive copy of the index's `REUC` resolution records
// in sorted path order.
func (idx *Index) ResolveUndo() []ResolveUndoEntry {
	if idx == nil {
		return nil
	}
	return slices.Clone(idx.resolveUndo)
}

// SetResolveUndo validates and replaces the index's `REUC` resolution records.
func (idx *Index) SetResolveUndo(records []ResolveUndoEntry) error {
	if idx == nil || !idx.format.Valid() {
		return &InvalidEntryError{Reason: "index has unset or invalid object format"}
	}
	if len(records) == 0 {
		idx.resolveUndo = nil
		return nil
	}
	sorted := slices.Clone(records)
	slices.SortFunc(sorted, func(a, b ResolveUndoEntry) int {
		return strings.Compare(a.Path, b.Path)
	})
	for i, r := range sorted {
		if err := ValidateResolveUndoEntry(r, idx.Format(), idx.validator); err != nil {
			return err
		}
		if i > 0 && sorted[i-1].Path == r.Path {
			return &InvalidEntryError{Path: r.Path, Reason: "duplicate ResolveUndoEntry path"}
		}
	}
	idx.resolveUndo = sorted
	return nil
}

// ClearResolveUndo removes all `REUC` resolution records from idx.
func (idx *Index) ClearResolveUndo() {
	if idx != nil {
		idx.resolveUndo = nil
	}
}

// CacheTree returns a deep copy of the index's `TREE` cache-tree root, or nil.
func (idx *Index) CacheTree() *CacheTree {
	if idx == nil {
		return nil
	}
	return CloneCacheTree(idx.cacheTree)
}

// SetCacheTree sets the index's `TREE` cache-tree root to a deep copy of root.
func (idx *Index) SetCacheTree(root *CacheTree) {
	if idx != nil {
		idx.cacheTree = cloneUnverifiedCacheTree(root)
	}
}

// Set places e into idx without a cached stat fingerprint and without replacing
// directory/file conflicting paths.
func (idx *Index) Set(e Entry) error {
	_, err := idx.SetWithOptions(e, SetOptions{})
	return err
}

// SetStat places e into idx while preserving e.Stat (used when recording an
// observed filesystem fingerprint alongside an entry).
func (idx *Index) SetStat(e Entry, replaceDirFile bool) (MutationResult, error) {
	return idx.SetWithOptions(e, SetOptions{
		ReplaceDirectoryFile: replaceDirFile,
		KeepStat:             true,
	})
}

// UpdateEntryStat updates the cached [Stat] fingerprint of the existing entry
// at `(path, stage)` in place without invalidating [CacheTree] or modifying
// `REUC` resolution records. It returns false if idx is nil, no entry exists at
// `(path, stage)`, or the entry's cached Stat already equals st.
func (idx *Index) UpdateEntryStat(path string, stage Stage, st Stat) bool {
	if idx == nil {
		return false
	}
	pos, found := slices.BinarySearchFunc(idx.entries, Entry{Path: path, Stage: stage}, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	if !found || idx.entries[pos].Stat == st {
		return false
	}
	idx.entries[pos].Stat = st
	return true
}

// findDFConflictPaths returns all existing paths in sorted entries that conflict
// as directory/file with (path, stage) in ascending path order using O(depth * log N)
// binary-search probes.
func findDFConflictPaths(entries []Entry, path string, stage Stage) []string {
	if len(entries) == 0 {
		return nil
	}
	norm := strings.TrimSuffix(path, "/")
	if norm == "" {
		return nil
	}
	var out []string
	probeExact := func(cand string) {
		pos, found := slices.BinarySearchFunc(entries, Entry{Path: cand, Stage: stage}, func(a, b Entry) int {
			return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
		})
		if found {
			out = append(out, entries[pos].Path)
		}
	}

	// 1. Ancestor file ("a", "a/b") and sparse-dir ("a/", "a/b/") prefixes in ascending byte order.
	for i := 0; i < len(norm); i++ {
		if norm[i] == '/' {
			probeExact(norm[:i])
			probeExact(norm[:i+1])
		}
	}

	// 2. When path is a trailing-slash sparse dir ("dir/"), probe the plain file at "dir"
	// (Step 3 below covers "dir/" and descendants when path == norm).
	if path != norm {
		probeExact(norm)
	}

	// 3. Descendant entries strictly under norm + "/" in [norm+"/", norm+"0").
	descPrefix := norm + "/"
	descEnd := norm + "0" // '0' == '/' + 1 in ASCII
	start, _ := slices.BinarySearchFunc(entries, Entry{Path: descPrefix, Stage: StageMerged}, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	for i := start; i < len(entries) && entries[i].Path < descEnd; i++ {
		existing := entries[i]
		if existing.Stage == stage && existing.Path != path {
			out = append(out, existing.Path)
		}
	}
	return out
}

// SetWithOptions places e into idx according to opts, maintaining canonical
// `(path, stage)` ordering, stage exclusivity, within-stage directory/file
// prefix exclusivity, `REUC` conflict capture, and `TREE` path-ancestor
// invalidation.
func (idx *Index) SetWithOptions(e Entry, opts SetOptions) (MutationResult, error) {
	if idx == nil || !idx.format.Valid() {
		return MutationResult{}, &InvalidEntryError{Path: e.Path, Stage: e.Stage, Reason: "index has unset or invalid object format"}
	}
	if err := ValidateEntry(e, idx.format, opts.AllowSparseDir, idx.validator); err != nil {
		return MutationResult{}, err
	}
	if !opts.KeepStat {
		e.Stat = Stat{}
	}

	// Check for within-stage directory/file prefix conflicts in O(depth * log N).
	dfConflictPaths := findDFConflictPaths(idx.entries, e.Path, e.Stage)
	if len(dfConflictPaths) > 0 && !opts.ReplaceDirectoryFile {
		return MutationResult{}, &InvalidEntryError{
			Path:   e.Path,
			Stage:  e.Stage,
			Reason: fmt.Sprintf("directory/file conflict with existing entry %q (stage %d)", dfConflictPaths[0], e.Stage),
		}
	}

	var res MutationResult
	for _, conflictPath := range dfConflictPaths {
		if e.Stage == StageMerged {
			if idx.removeAllAtPath(conflictPath, true) {
				res.Removed = append(res.Removed, conflictPath)
			}
		} else {
			if removed, ok := idx.takeStageAtPath(conflictPath, e.Stage); ok {
				idx.saveConflictStagesToREUC(conflictPath, []Entry{removed})
				if len(idx.PathEntries(conflictPath)) == 0 {
					res.Removed = append(res.Removed, conflictPath)
				}
			}
		}
	}

	pathExisted := false
	existingAtPath := idx.PathEntries(e.Path)
	if len(existingAtPath) > 0 {
		pathExisted = true
		if e.Stage == StageMerged {
			// Setting stage 0 replaces any stages 1..3 and records them in REUC.
			idx.saveConflictStagesToREUC(e.Path, existingAtPath)
			idx.removeAllAtPath(e.Path, false)
		} else {
			// Setting stage 1..3 replaces any stage-0 entry at e.Path
			// or any existing entry at the same stage.
			idx.removeStageAtPath(e.Path, StageMerged)
			idx.removeStageAtPath(e.Path, e.Stage)
		}
	}

	pos, _ := slices.BinarySearchFunc(idx.entries, e, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	idx.entries = slices.Insert(idx.entries, pos, e)
	InvalidateCacheTreePath(idx.cacheTree, e.Path)

	if pathExisted {
		res.Updated = []string{e.Path}
	} else {
		res.Added = []string{e.Path}
	}
	return res, nil
}

// SetBatch validates and stages all entries into idx atomically in a single
// bulk merge pass, maintaining canonical `(path, stage)` ordering, stage and
// directory/file exclusivity, `REUC` conflict capture, and `TREE` path-ancestor
// invalidation. If any entry is invalid or conflicts (within entries or with
// existing entries when opts.ReplaceDirectoryFile is false), idx is left
// unmodified.
func (idx *Index) SetBatch(entries []Entry, opts SetOptions) (MutationResult, error) {
	if idx == nil || !idx.format.Valid() {
		var first Entry
		if len(entries) > 0 {
			first = entries[0]
		}
		return MutationResult{}, &InvalidEntryError{Path: first.Path, Stage: first.Stage, Reason: "index has unset or invalid object format"}
	}
	if len(entries) == 0 {
		return MutationResult{}, nil
	}
	if len(entries) == 1 {
		return idx.SetWithOptions(entries[0], opts)
	}

	batch := make([]Entry, len(entries))
	for i, e := range entries {
		if err := ValidateEntry(e, idx.format, opts.AllowSparseDir, idx.validator); err != nil {
			return MutationResult{}, err
		}
		if !opts.KeepStat {
			e.Stat = Stat{}
		}
		batch[i] = e
	}

	slices.SortFunc(batch, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})

	// 1. Validate intra-batch stage exclusivity and within-stage D/F prefix exclusivity.
	var seenNormByStage [4]map[string]string
	batchPathMask := make(map[string]uint8, len(batch))
	for i, e := range batch {
		if i > 0 && batch[i-1].Path == e.Path {
			if batch[i-1].Stage == e.Stage {
				return MutationResult{}, &InvalidEntryError{
					Path:   e.Path,
					Stage:  e.Stage,
					Reason: "duplicate entry in batch",
				}
			}
			if batch[i-1].Stage == StageMerged || e.Stage == StageMerged {
				return MutationResult{}, &InvalidEntryError{
					Path:   e.Path,
					Stage:  e.Stage,
					Reason: "cannot mix stage 0 and conflict stages for path in batch",
				}
			}
		}
		batchPathMask[e.Path] |= 1 << e.Stage
		stageMap := seenNormByStage[e.Stage]
		if stageMap == nil {
			stageMap = make(map[string]string, len(batch))
			seenNormByStage[e.Stage] = stageMap
		}
		norm := strings.TrimSuffix(e.Path, "/")
		if prevRaw, exists := stageMap[norm]; exists && prevRaw != e.Path {
			return MutationResult{}, &InvalidEntryError{
				Path:   e.Path,
				Stage:  e.Stage,
				Reason: fmt.Sprintf("directory/file conflict with batch entry %q (stage %d)", prevRaw, e.Stage),
			}
		}
		for k := 0; k < len(norm); k++ {
			if norm[k] == '/' {
				if prevRaw, exists := stageMap[norm[:k]]; exists {
					return MutationResult{}, &InvalidEntryError{
						Path:   e.Path,
						Stage:  e.Stage,
						Reason: fmt.Sprintf("directory/file conflict with batch entry %q (stage %d)", prevRaw, e.Stage),
					}
				}
			}
		}
		stageMap[norm] = e.Path
	}

	// 2. Probe cross-index D/F conflicts against surviving existing entries before mutating idx.
	const removeAllMask uint8 = 1 << 7
	var dfRemoval map[string]uint8
	for _, e := range batch {
		rawConflicts := findDFConflictPaths(idx.entries, e.Path, e.Stage)
		if len(rawConflicts) == 0 {
			continue
		}
		var conflicts []string
		for _, cPath := range rawConflicts {
			if bMask := batchPathMask[cPath]; bMask != 0 {
				if e.Stage == StageMerged || bMask&(1<<StageMerged) != 0 {
					// Existing (cPath, e.Stage) is already replaced at exact path cPath by batch.
					continue
				}
			}
			conflicts = append(conflicts, cPath)
		}
		if len(conflicts) == 0 {
			continue
		}
		if !opts.ReplaceDirectoryFile {
			return MutationResult{}, &InvalidEntryError{
				Path:   e.Path,
				Stage:  e.Stage,
				Reason: fmt.Sprintf("directory/file conflict with existing entry %q (stage %d)", conflicts[0], e.Stage),
			}
		}
		if dfRemoval == nil {
			dfRemoval = make(map[string]uint8)
		}
		for _, cPath := range conflicts {
			if e.Stage == StageMerged {
				dfRemoval[cPath] = removeAllMask
			} else if dfRemoval[cPath] != removeAllMask {
				dfRemoval[cPath] |= 1 << e.Stage
			}
		}
	}

	// 3. Linear two-pointer path-run merge of surviving idx.entries and sorted batch.
	var res MutationResult
	merged := make([]Entry, 0, len(idx.entries)+len(batch))
	i, j := 0, 0
	for i < len(idx.entries) || j < len(batch) {
		var cmpPath int
		switch {
		case i >= len(idx.entries):
			cmpPath = 1
		case j >= len(batch):
			cmpPath = -1
		default:
			cmpPath = strings.Compare(idx.entries[i].Path, batch[j].Path)
		}

		if cmpPath < 0 {
			existPath := idx.entries[i].Path
			iEnd := i + 1
			for iEnd < len(idx.entries) && idx.entries[iEnd].Path == existPath {
				iEnd++
			}
			existRun := idx.entries[i:iEnd]
			i = iEnd

			mask := dfRemoval[existPath]
			if mask == 0 {
				merged = append(merged, existRun...)
				continue
			}
			if mask == removeAllMask {
				idx.saveConflictStagesToREUC(existPath, existRun)
				InvalidateCacheTreePath(idx.cacheTree, existPath)
				res.Removed = append(res.Removed, existPath)
				continue
			}
			keptStart := len(merged)
			var removedConflict []Entry
			for _, ex := range existRun {
				if mask&(1<<ex.Stage) != 0 {
					removedConflict = append(removedConflict, ex)
					continue
				}
				merged = append(merged, ex)
			}
			if len(removedConflict) > 0 {
				idx.saveConflictStagesToREUC(existPath, removedConflict)
				InvalidateCacheTreePath(idx.cacheTree, existPath)
				if len(merged) == keptStart {
					res.Removed = append(res.Removed, existPath)
				}
			}
			continue
		}

		if cmpPath > 0 {
			batchPath := batch[j].Path
			jEnd := j + 1
			for jEnd < len(batch) && batch[jEnd].Path == batchPath {
				jEnd++
			}
			merged = append(merged, batch[j:jEnd]...)
			j = jEnd
			InvalidateCacheTreePath(idx.cacheTree, batchPath)
			res.Added = append(res.Added, batchPath)
			continue
		}

		// existPath == batchPath: update existing path.
		path := batch[j].Path
		iEnd := i + 1
		for iEnd < len(idx.entries) && idx.entries[iEnd].Path == path {
			iEnd++
		}
		existRun := idx.entries[i:iEnd]
		i = iEnd

		jEnd := j + 1
		for jEnd < len(batch) && batch[jEnd].Path == path {
			jEnd++
		}
		batchRun := batch[j:jEnd]
		j = jEnd

		mask := dfRemoval[path]
		if batchRun[0].Stage == StageMerged || mask == removeAllMask {
			idx.saveConflictStagesToREUC(path, existRun)
			merged = append(merged, batchRun...)
		} else {
			var batchStages uint8
			for _, be := range batchRun {
				batchStages |= 1 << be.Stage
			}
			var combined [4]Entry
			var present [4]bool
			var removedDF []Entry
			for _, ex := range existRun {
				if ex.Stage == StageMerged || (mask&(1<<ex.Stage)) != 0 || (batchStages&(1<<ex.Stage)) != 0 {
					if ex.Stage.IsConflict() && (mask&(1<<ex.Stage)) != 0 && (batchStages&(1<<ex.Stage)) == 0 {
						removedDF = append(removedDF, ex)
					}
					continue
				}
				combined[ex.Stage] = ex
				present[ex.Stage] = true
			}
			if len(removedDF) > 0 {
				idx.saveConflictStagesToREUC(path, removedDF)
			}
			for _, be := range batchRun {
				combined[be.Stage] = be
				present[be.Stage] = true
			}
			for st := StageBase; st <= StageTheirs; st++ {
				if present[st] {
					merged = append(merged, combined[st])
				}
			}
		}
		InvalidateCacheTreePath(idx.cacheTree, path)
		res.Updated = append(res.Updated, path)
	}

	idx.entries = merged
	return res, nil
}

func (idx *Index) saveConflictStagesToREUC(path string, entries []Entry) {
	pos, found := slices.BinarySearchFunc(idx.resolveUndo, path, func(r ResolveUndoEntry, target string) int {
		return strings.Compare(r.Path, target)
	})
	var rec ResolveUndoEntry
	if found {
		rec = idx.resolveUndo[pos]
	} else {
		rec.Path = path
	}
	hasConflict := false
	for _, e := range entries {
		if e.Stage.IsConflict() {
			rec.Stages[e.Stage-1] = ResolveUndoStage{
				Mode: e.Mode,
				ID:   e.ID,
			}
			hasConflict = true
		}
	}
	if !hasConflict {
		return
	}
	if found {
		idx.resolveUndo[pos] = rec
	} else {
		idx.resolveUndo = slices.Insert(idx.resolveUndo, pos, rec)
	}
}

func (idx *Index) removeAllAtPath(path string, saveREUC bool) bool {
	start, _ := slices.BinarySearchFunc(idx.entries, Entry{Path: path, Stage: StageMerged}, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	end := start
	for end < len(idx.entries) && idx.entries[end].Path == path {
		end++
	}
	if start == end {
		return false
	}
	if saveREUC {
		idx.saveConflictStagesToREUC(path, idx.entries[start:end])
	}
	idx.entries = slices.Delete(idx.entries, start, end)
	InvalidateCacheTreePath(idx.cacheTree, path)
	return true
}

func (idx *Index) takeStageAtPath(path string, stage Stage) (Entry, bool) {
	pos, found := slices.BinarySearchFunc(idx.entries, Entry{Path: path, Stage: stage}, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	if !found {
		return Entry{}, false
	}
	removed := idx.entries[pos]
	idx.entries = slices.Delete(idx.entries, pos, pos+1)
	InvalidateCacheTreePath(idx.cacheTree, path)
	return removed, true
}

func (idx *Index) removeStageAtPath(path string, stage Stage) bool {
	_, ok := idx.takeStageAtPath(path, stage)
	return ok
}

// Remove deletes all entries at every stage for each given path, saving any
// removed conflict stages (1..3) into `REUC` and invalidating affected `TREE`
// cache-tree nodes.
func (idx *Index) Remove(paths ...string) (MutationResult, error) {
	for _, p := range paths {
		if err := ValidateEntryPath(p, true); err != nil {
			return MutationResult{}, err
		}
	}
	var res MutationResult
	for _, p := range paths {
		if idx.removeAllAtPath(p, true) {
			res.Removed = append(res.Removed, p)
		}
	}
	return res, nil
}

// RemoveStage removes a single `(path, stage)` entry from idx without recording
// a `REUC` resolution entry.
func (idx *Index) RemoveStage(path string, stage Stage) (bool, error) {
	if !stage.Valid() {
		return false, &InvalidEntryError{Path: path, Stage: stage, Reason: fmt.Sprintf("invalid stage %d", stage)}
	}
	if err := ValidateEntryPath(path, true); err != nil {
		return false, err
	}
	return idx.removeStageAtPath(path, stage), nil
}

// SetFlags updates the entry flags for `(path, stage)` while leaving Mode, ID,
// and Stat untouched.
func (idx *Index) SetFlags(path string, stage Stage, flags Flags) (MutationResult, error) {
	if !stage.Valid() {
		return MutationResult{}, &InvalidEntryError{Path: path, Stage: stage, Reason: fmt.Sprintf("invalid stage %d", stage)}
	}
	if err := ValidateEntryPath(path, true); err != nil {
		return MutationResult{}, err
	}
	if flags.IntentToAdd && stage != StageMerged {
		return MutationResult{}, &InvalidEntryError{
			Path:   path,
			Stage:  stage,
			Reason: "IntentToAdd flag is only valid at stage 0",
		}
	}
	pos, found := slices.BinarySearchFunc(idx.entries, Entry{Path: path, Stage: stage}, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	if !found {
		return MutationResult{}, &InvalidEntryError{
			Path:   path,
			Stage:  stage,
			Reason: "entry not found",
		}
	}
	if idx.entries[pos].Mode == object.ModeDir && !flags.SkipWorktree {
		return MutationResult{}, &InvalidEntryError{
			Path:   path,
			Stage:  stage,
			Reason: "sparse-directory entry requires SkipWorktree flag",
		}
	}
	if idx.entries[pos].Flags.IntentToAdd != flags.IntentToAdd {
		InvalidateCacheTreePath(idx.cacheTree, path)
	}
	idx.entries[pos].Flags = flags
	return MutationResult{Updated: []string{path}}, nil
}

// SetPathFlags updates the entry flags for all entries at path while leaving
// Mode, ID, and Stat untouched.
func (idx *Index) SetPathFlags(path string, flags Flags) (MutationResult, error) {
	if err := ValidateEntryPath(path, true); err != nil {
		return MutationResult{}, err
	}
	start, _ := slices.BinarySearchFunc(idx.entries, Entry{Path: path, Stage: StageMerged}, func(a, b Entry) int {
		return CompareEntryKey(a.Path, a.Stage, b.Path, b.Stage)
	})
	end := start
	for end < len(idx.entries) && idx.entries[end].Path == path {
		if flags.IntentToAdd && idx.entries[end].Stage != StageMerged {
			return MutationResult{}, &InvalidEntryError{
				Path:   path,
				Stage:  idx.entries[end].Stage,
				Reason: "IntentToAdd flag is only valid at stage 0",
			}
		}
		if idx.entries[end].Mode == object.ModeDir && !flags.SkipWorktree {
			return MutationResult{}, &InvalidEntryError{
				Path:   path,
				Stage:  idx.entries[end].Stage,
				Reason: "sparse-directory entry requires SkipWorktree flag",
			}
		}
		end++
	}
	if start == end {
		return MutationResult{}, &InvalidEntryError{Path: path, Reason: "entry not found"}
	}
	itaChanged := false
	for i := start; i < end; i++ {
		if idx.entries[i].Flags.IntentToAdd != flags.IntentToAdd {
			itaChanged = true
		}
		idx.entries[i].Flags = flags
	}
	if itaChanged {
		InvalidateCacheTreePath(idx.cacheTree, path)
	}
	return MutationResult{Updated: []string{path}}, nil
}

// Resolve replaces a conflicted path's entries (stages 1..3) with a single
// settled stage-0 entry holding mode and id, recording the former conflict
// stages in `REUC`.
func (idx *Index) Resolve(path string, mode object.Mode, id object.ID) (MutationResult, error) {
	if idx == nil || !idx.format.Valid() {
		return MutationResult{}, &InvalidEntryError{Path: path, Stage: StageMerged, Reason: "index has unset or invalid object format"}
	}
	entry := Entry{
		Path:  path,
		Mode:  mode,
		ID:    id,
		Stage: StageMerged,
	}
	if err := ValidateEntry(entry, idx.Format(), false, idx.validator); err != nil {
		return MutationResult{}, err
	}
	if !idx.IsPathConflicted(path) {
		return MutationResult{}, &InvalidEntryError{
			Path:   path,
			Stage:  StageMerged,
			Reason: "cannot resolve path that is not in conflict",
		}
	}
	return idx.SetWithOptions(entry, SetOptions{})
}

// Unresolve restores the saved conflict stages (1..3) for each named path from
// the index's `REUC` resolution records, removing any stage-0 entry at the path
// and consuming the `REUC` record.
func (idx *Index) Unresolve(paths ...string) (MutationResult, error) {
	if idx == nil || !idx.format.Valid() {
		return MutationResult{}, &InvalidEntryError{Reason: "index has unset or invalid object format"}
	}
	for _, p := range paths {
		if err := ValidateEntryPath(p, false); err != nil {
			return MutationResult{}, err
		}
	}
	work := idx.Clone()

	var res MutationResult
	for _, p := range paths {
		pos, found := slices.BinarySearchFunc(work.resolveUndo, p, func(r ResolveUndoEntry, target string) int {
			return strings.Compare(r.Path, target)
		})
		if !found {
			if work.IsPathConflicted(p) {
				// Already unmerged.
				continue
			}
			return MutationResult{}, &InvalidEntryError{
				Path:   p,
				Reason: "no resolve-undo record for path",
			}
		}
		rec := work.resolveUndo[pos]
		work.removeAllAtPath(p, false)
		for i, st := range rec.Stages {
			if st.Mode == 0 {
				continue
			}
			stageEntry := Entry{
				Path:  p,
				Mode:  st.Mode,
				ID:    st.ID,
				Stage: Stage(i + 1),
			}
			if _, err := work.SetWithOptions(stageEntry, SetOptions{}); err != nil {
				return MutationResult{}, err
			}
		}
		pos, found = slices.BinarySearchFunc(work.resolveUndo, p, func(r ResolveUndoEntry, target string) int {
			return strings.Compare(r.Path, target)
		})
		if found {
			work.resolveUndo = slices.Delete(work.resolveUndo, pos, pos+1)
		}
		InvalidateCacheTreePath(work.cacheTree, p)
		res.Updated = append(res.Updated, p)
	}
	*idx = *work
	return res, nil
}

// EqualLogical reports whether idx and other have the exact same logical entry
// list (`Path`, `Stage`, `Mode`, `ID`, and `Flags`), ignoring `Stat`
// fingerprints, `REUC`, `TREE`, and format version.
func (idx *Index) EqualLogical(other *Index) bool {
	if idx == nil || other == nil {
		return idx == other
	}
	return idx.Format().Valid() &&
		idx.Format() == other.Format() &&
		slices.EqualFunc(idx.entries, other.entries, EntryEqualLogical)
}

// EqualValue reports whether idx and other have index value agreement:
// identical format, complete ordered entries (including all flags and cached
// `Stat` fingerprints), and complete `REUC` resolution records.
func (idx *Index) EqualValue(other *Index) bool {
	if idx == nil || other == nil {
		return idx == other
	}
	return idx.Format().Valid() &&
		idx.Format() == other.Format() &&
		slices.EqualFunc(idx.entries, other.entries, EntryEqualValue) &&
		ResolveUndoEqual(idx.resolveUndo, other.resolveUndo)
}
