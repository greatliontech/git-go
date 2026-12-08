package notes

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// MergeStrategy selects how conflicting note changes on the same annotated
// object are resolved during [Merge] and [MergeTrees].
type MergeStrategy uint8

const (
	// StrategyManual omits conflicted notes from the partial tree and reports
	// them as structured [NoteConflict] entries.
	StrategyManual MergeStrategy = iota
	// StrategyOurs resolves conflicting notes to the local (ours) note or absence.
	StrategyOurs
	// StrategyTheirs resolves conflicting notes to the remote (theirs) note or absence.
	StrategyTheirs
	// StrategyUnion resolves conflicting notes via [CombineConcatenate].
	StrategyUnion
	// StrategyCatSortUniq resolves conflicting notes via [CombineCatSortUniq].
	StrategyCatSortUniq
)

// Valid reports whether s is a defined [MergeStrategy].
func (s MergeStrategy) Valid() bool {
	return s <= StrategyCatSortUniq
}

// String returns the canonical name of s.
func (s MergeStrategy) String() string {
	switch s {
	case StrategyManual:
		return "manual"
	case StrategyOurs:
		return "ours"
	case StrategyTheirs:
		return "theirs"
	case StrategyUnion:
		return "union"
	case StrategyCatSortUniq:
		return "cat_sort_uniq"
	default:
		return fmt.Sprintf("MergeStrategy(%d)", s)
	}
}

// ParseMergeStrategy parses a Git notes merge strategy name ("manual", "ours",
// "theirs", "union", or "cat_sort_uniq") into a [MergeStrategy].
func ParseMergeStrategy(name string) (MergeStrategy, error) {
	switch name {
	case "manual":
		return StrategyManual, nil
	case "ours":
		return StrategyOurs, nil
	case "theirs":
		return StrategyTheirs, nil
	case "union":
		return StrategyUnion, nil
	case "cat_sort_uniq":
		return StrategyCatSortUniq, nil
	default:
		return 0, &UnknownMergeStrategyError{Strategy: name}
	}
}

// MergeOptions configures [Merge] and [MergeTrees]. The zero value selects
// [StrategyManual].
type MergeOptions struct {
	Strategy MergeStrategy
}

// DefaultMergeOptions returns the default [MergeOptions] ([StrategyManual]).
func DefaultMergeOptions() MergeOptions {
	return MergeOptions{Strategy: StrategyManual}
}

// NoteSide describes one side's note state in a [NoteConflict]. An empty blob
// has ID equal to format.EmptyBlobID() (and [NoteSide.Present] true), whereas
// absence has a zero ID ([NoteSide.Present] false).
type NoteSide struct {
	ID object.ID
}

// Present reports whether this side carries a note blob (including a 0-byte
// empty blob).
func (s NoteSide) Present() bool {
	return s.ID.IsSet()
}

// NoteConflict records an unresolved 3-way note conflict on AnnotatedID under
// [StrategyManual].
type NoteConflict struct {
	AnnotatedID object.ID
	Base        NoteSide
	Ours        NoteSide
	Theirs      NoteSide
}

// NonNoteSide describes one side's non-note path state in a [NonNoteConflict].
type NonNoteSide struct {
	Mode object.Mode
	ID   object.ID
}

// Present reports whether this side carries a non-note entry.
func (s NonNoteSide) Present() bool {
	return s.ID.IsSet()
}

// NonNoteConflict records an unresolved 3-way conflict on a non-note path.
type NonNoteConflict struct {
	Path   string
	Base   NonNoteSide
	Ours   NonNoteSide
	Theirs NonNoteSide
}

type conflictBlobTriple struct {
	base   object.Blob
	ours   object.Blob
	theirs object.Blob
}

type conflictEntryTriple struct {
	base   object.Entry
	ours   object.Entry
	theirs object.Entry
}

// MergeResult is an immutable snapshot of a merged or partial notes [Tree]
// together with any unresolved note and non-note conflicts.
type MergeResult struct {
	format           object.Format
	strategy         MergeStrategy
	tree             *Tree
	noteConflicts    []NoteConflict
	nonNoteConflicts []NonNoteConflict

	conflictBlobs    map[object.ID]conflictBlobTriple
	conflictNonNotes map[string]conflictEntryTriple
}

// Format returns the hash format of r.
func (r *MergeResult) Format() object.Format {
	if r == nil {
		return object.FormatUnset
	}
	return r.format
}

// Strategy returns the [MergeStrategy] used to compute r.
func (r *MergeResult) Strategy() MergeStrategy {
	if r == nil {
		return StrategyManual
	}
	return r.strategy
}

// Tree returns a defensive clone of the merged (or partial) notes [Tree].
func (r *MergeResult) Tree() *Tree {
	if r == nil || r.tree == nil {
		return nil
	}
	return r.tree.Clone()
}

// NoteConflicts returns a defensive copy of unresolved note conflicts in
// ascending AnnotatedID order.
func (r *MergeResult) NoteConflicts() []NoteConflict {
	if r == nil {
		return nil
	}
	return slices.Clone(r.noteConflicts)
}

// NonNoteConflicts returns a defensive copy of unresolved non-note path
// conflicts in ascending Path order.
func (r *MergeResult) NonNoteConflicts() []NonNoteConflict {
	if r == nil {
		return nil
	}
	return slices.Clone(r.nonNoteConflicts)
}

// HasConflicts reports whether the merge produced any unresolved note or
// non-note conflicts.
func (r *MergeResult) HasConflicts() bool {
	if r == nil {
		return false
	}
	return len(r.noteConflicts) > 0 || len(r.nonNoteConflicts) > 0
}

// NoteConflictBlobs returns the bound [object.Blob] handles (nil where absent)
// for a conflicted annotatedID recorded in [MergeResult.NoteConflicts].
func (r *MergeResult) NoteConflictBlobs(annotatedID object.ID) (base, ours, theirs object.Blob, ok bool) {
	if r == nil || r.conflictBlobs == nil {
		return nil, nil, nil, false
	}
	triple, found := r.conflictBlobs[annotatedID]
	if !found {
		return nil, nil, nil, false
	}
	return triple.base, triple.ours, triple.theirs, true
}

// NonNoteConflictEntries returns the bound [object.Entry] handles (nil where
// absent, and retaining any synthesized directory [object.Tree] for
// file-vs-directory conflicts) for a conflicted path recorded in
// [MergeResult.NonNoteConflicts].
func (r *MergeResult) NonNoteConflictEntries(path string) (base, ours, theirs object.Entry, ok bool) {
	if r == nil || r.conflictNonNotes == nil {
		return nil, nil, nil, false
	}
	triple, found := r.conflictNonNotes[path]
	if !found {
		return nil, nil, nil, false
	}
	return triple.base, triple.ours, triple.theirs, true
}

// MergeResolutions supplies explicit per-conflict resolutions for
// [MergeResult.Resolve]. Each conflicted AnnotatedID must be present as a key
// in Notes (mapping to a replacement [object.Blob], or nil to delete the
// annotation), and each conflicted non-note path must be present as a key in
// NonNotes (mapping to a replacement [object.Entry], or nil to delete the
// path).
type MergeResolutions struct {
	Notes    map[object.ID]object.Blob
	NonNotes map[string]object.Entry
}

// FormatMergeMessage formats the canonical Git notes merge commit message for
// merging remoteRef into localRef, appending the tab-indented Conflicts section
// when note conflicts exist.
func FormatMergeMessage(localRef, remoteRef string, conflicts []NoteConflict) string {
	var b strings.Builder
	b.WriteString("Merged notes from ")
	b.WriteString(remoteRef)
	b.WriteString(" into ")
	b.WriteString(localRef)
	if len(conflicts) == 0 {
		return b.String()
	}
	sorted := slices.Clone(conflicts)
	slices.SortFunc(sorted, func(a, c NoteConflict) int {
		return object.CompareID(a.AnnotatedID, c.AnnotatedID)
	})
	b.WriteString("\n\nConflicts:\n")
	for _, c := range sorted {
		b.WriteByte('\t')
		b.WriteString(c.AnnotatedID.String())
		b.WriteByte('\n')
	}
	return b.String()
}

// MergeTrees opens base, ours, and theirs as notes trees (treating nil trees as
// empty) and executes [Merge].
func MergeTrees(
	ctx context.Context,
	format object.Format,
	base, ours, theirs object.Tree,
	opts MergeOptions,
) (*MergeResult, error) {
	assertContext(ctx)
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if !opts.Strategy.Valid() {
		return nil, &UnknownMergeStrategyError{Strategy: opts.Strategy.String()}
	}
	baseNotes, err := Open(ctx, format, base)
	if err != nil {
		return nil, err
	}
	oursNotes, err := Open(ctx, format, ours)
	if err != nil {
		return nil, err
	}
	theirsNotes, err := Open(ctx, format, theirs)
	if err != nil {
		return nil, err
	}
	return Merge(ctx, format, baseNotes, oursNotes, theirsNotes, opts)
}

// Merge performs a fanout-independent 3-way merge of notes keyed by
// AnnotatedID alongside a path-keyed 3-way merge of non-note entries. Nil base,
// ours, or theirs trees are treated as empty notes trees for format, and input
// Trees are never mutated.
func Merge(
	ctx context.Context,
	format object.Format,
	base, ours, theirs *Tree,
	opts MergeOptions,
) (*MergeResult, error) {
	assertContext(ctx)
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if !opts.Strategy.Valid() {
		return nil, &UnknownMergeStrategyError{Strategy: opts.Strategy.String()}
	}
	for _, tr := range []*Tree{base, ours, theirs} {
		if tr == nil {
			continue
		}
		if tr.format.Valid() && tr.format != format {
			return nil, &object.FormatMismatchError{Expected: format, Actual: tr.format}
		}
		if err := tr.validateReceiver(); err != nil {
			return nil, err
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	bTree, err := cloneOrEmpty(format, base)
	if err != nil {
		return nil, err
	}
	oTree, err := cloneOrEmpty(format, ours)
	if err != nil {
		return nil, err
	}
	rTree, err := cloneOrEmpty(format, theirs)
	if err != nil {
		return nil, err
	}
	resultTree := oTree.Clone()

	var noteConflicts []NoteConflict
	var conflictBlobs map[object.ID]conflictBlobTriple
	if opts.Strategy == StrategyManual {
		conflictBlobs = make(map[object.ID]conflictBlobTriple)
	}

	if err := mergeNotes(
		ctx,
		bTree, oTree, rTree, resultTree,
		opts.Strategy,
		&noteConflicts,
		conflictBlobs,
	); err != nil {
		return nil, err
	}

	// Unpack any unloaded fanout subtrees across all three trees that overlap
	// any known non-note path until reaching a fixed point so hidden non-notes
	// inside untouched 2-hex-digit buckets participate in 3-way non-note merge.
	for {
		prevTotal := len(bTree.nonNotes) + len(oTree.nonNotes) + len(rTree.nonNotes)
		paths := make([]string, 0, prevTotal)
		for _, list := range [][]nonNoteRecord{bTree.nonNotes, oTree.nonNotes, rTree.nonNotes} {
			for _, rec := range list {
				paths = append(paths, rec.info.Path)
			}
		}
		for _, p := range paths {
			for _, tr := range []*Tree{bTree, oTree, rTree} {
				if err := tr.unpackSubtreesMatchingPathPrefix(ctx, p); err != nil {
					return nil, err
				}
			}
		}
		if len(bTree.nonNotes)+len(oTree.nonNotes)+len(rTree.nonNotes) == prevTotal {
			break
		}
	}

	mergedNonNotes, nonNoteConflicts, conflictNonNotes, err := mergeNonNotes(
		ctx,
		format,
		bTree.nonNotes,
		oTree.nonNotes,
		rTree.nonNotes,
	)
	if err != nil {
		return nil, err
	}

	// Unpack any unloaded subtree in resultTree overlapping base, ours, theirs,
	// or merged non-note paths before assigning resultTree.nonNotes so deleted
	// or modified non-notes are never resurrected from stale unloaded subtrees.
	for _, list := range [][]nonNoteRecord{bTree.nonNotes, oTree.nonNotes, rTree.nonNotes, mergedNonNotes} {
		for _, rec := range list {
			if err := resultTree.unpackSubtreesMatchingPathPrefix(ctx, rec.info.Path); err != nil {
				return nil, err
			}
		}
	}
	resultTree.nonNotes = mergedNonNotes

	return &MergeResult{
		format:           format,
		strategy:         opts.Strategy,
		tree:             resultTree,
		noteConflicts:    noteConflicts,
		nonNoteConflicts: nonNoteConflicts,
		conflictBlobs:    conflictBlobs,
		conflictNonNotes: conflictNonNotes,
	}, nil
}

func cloneOrEmpty(format object.Format, tr *Tree) (*Tree, error) {
	if tr == nil {
		return New(format)
	}
	return tr.Clone(), nil
}

func (t *Tree) hasNonNoteAtOrUnder(prefix string) bool {
	if _, found := slices.BinarySearchFunc(t.nonNotes, prefix, func(cur nonNoteRecord, p string) int {
		return strings.Compare(cur.info.Path, p)
	}); found {
		return true
	}
	prefixSlash := prefix + "/"
	idx, _ := slices.BinarySearchFunc(t.nonNotes, prefixSlash, func(cur nonNoteRecord, p string) int {
		return strings.Compare(cur.info.Path, p)
	})
	return idx < len(t.nonNotes) && strings.HasPrefix(t.nonNotes[idx].info.Path, prefixSlash)
}

func hasSkippedPrefix(skipped map[string]struct{}, hex string) bool {
	if len(skipped) == 0 {
		return false
	}
	for d := 2; d <= len(hex); d += 2 {
		if _, ok := skipped[hex[:d]]; ok {
			return true
		}
	}
	return false
}

func mergeNotes(
	ctx context.Context,
	bTree, oTree, rTree, resultTree *Tree,
	strategy MergeStrategy,
	conflicts *[]NoteConflict,
	conflictBlobs map[object.ID]conflictBlobTriple,
) error {
	skipped := make(map[string]struct{})

	// Phase 1: Skip untouched identical or ours-only lazy fanout subtrees
	// without reading them, and unpack only subtrees that differ across sides
	// or overlap notes or non-notes on another side. Skipped prefixes stay in
	// bTree/oTree/rTree so the subsequent non-note overlap loop still sees them.
	for {
		if err := checkContext(ctx); err != nil {
			return err
		}
		var prefixes []string
		seen := make(map[string]struct{})
		for _, tr := range []*Tree{bTree, oTree, rTree} {
			for p := range tr.unloaded {
				if hasSkippedPrefix(skipped, p) {
					continue
				}
				if _, dup := seen[p]; !dup {
					seen[p] = struct{}{}
					prefixes = append(prefixes, p)
				}
			}
		}
		if len(prefixes) == 0 {
			break
		}
		slices.SortFunc(prefixes, func(a, b string) int {
			return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
		})
		progressed := false
		for _, p := range prefixes {
			if err := checkContext(ctx); err != nil {
				return err
			}
			if hasSkippedPrefix(skipped, p) {
				continue
			}
			bSub, hasB := bTree.unloaded[p]
			oSub, hasO := oTree.unloaded[p]
			rSub, hasR := rTree.unloaded[p]
			if !hasB && !hasO && !hasR {
				continue
			}
			subPath := formatPrefixHexPath(p)
			noNonNotes := !bTree.hasNonNoteAtOrUnder(subPath) &&
				!oTree.hasNonNoteAtOrUnder(subPath) &&
				!rTree.hasNonNoteAtOrUnder(subPath)

			// Skip Rule A: only ours holds entries under p.
			skipOursOnly := hasO && !bTree.overlapsPrefix(p) && !rTree.overlapsPrefix(p) && noNonNotes
			// Skip Rule B: remote subtree is identical to base subtree.
			skipRemoteUnchanged := hasB && hasR && bSub.entry.TargetID() == rSub.entry.TargetID() && noNonNotes
			// Skip Rule C: ours and theirs subtrees are identical.
			skipSameSide := hasO && hasR && oSub.entry.TargetID() == rSub.entry.TargetID() && noNonNotes

			if skipOursOnly || skipRemoteUnchanged || skipSameSide {
				skipped[p] = struct{}{}
				continue
			}

			if hasB {
				if err := bTree.unpackPrefix(ctx, p); err != nil {
					return err
				}
				progressed = true
			}
			if hasO {
				if err := oTree.unpackPrefix(ctx, p); err != nil {
					return err
				}
				progressed = true
			}
			if hasR {
				if err := rTree.unpackPrefix(ctx, p); err != nil {
					return err
				}
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}

	// Phase 2: Merge all loaded notes across base, ours, and theirs in ascending
	// AnnotatedID order, omitting keys under skipped untouched subtrees.
	idSet := make(map[object.ID]struct{}, len(bTree.notes)+len(oTree.notes)+len(rTree.notes))
	for _, tr := range []*Tree{bTree, oTree, rTree} {
		for id := range tr.notes {
			if hasSkippedPrefix(skipped, id.String()) {
				continue
			}
			idSet[id] = struct{}{}
		}
	}
	if len(idSet) == 0 {
		return nil
	}
	ids := make([]object.ID, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, object.CompareID)
	for _, id := range ids {
		if err := checkContext(ctx); err != nil {
			return err
		}
		bRec, hasB := bTree.notes[id]
		oRec, hasO := oTree.notes[id]
		rRec, hasR := rTree.notes[id]
		if err := mergeSingleNote(
			ctx,
			resultTree,
			id,
			bRec, hasB,
			oRec, hasO,
			rRec, hasR,
			strategy,
			conflicts,
			conflictBlobs,
		); err != nil {
			return err
		}
	}
	return nil
}

func sameNoteBlob(a, b object.Blob) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ID() == b.ID()
}

func makeNoteSide(b object.Blob) NoteSide {
	if b == nil {
		return NoteSide{}
	}
	return NoteSide{
		ID: b.ID(),
	}
}

func mergeSingleNote(
	ctx context.Context,
	resultTree *Tree,
	id object.ID,
	bRec noteRecord, hasB bool,
	oRec noteRecord, hasO bool,
	rRec noteRecord, hasR bool,
	strategy MergeStrategy,
	conflicts *[]NoteConflict,
	conflictBlobs map[object.ID]conflictBlobTriple,
) error {
	var bBlob, oBlob, rBlob object.Blob
	if hasB {
		bBlob = bRec.blob
	}
	if hasO {
		oBlob = oRec.blob
	}
	if hasR {
		rBlob = rRec.blob
	}

	switch {
	case sameNoteBlob(bBlob, rBlob):
		// Remote unchanged: keep ours.
		return nil
	case sameNoteBlob(oBlob, rBlob):
		// Identical modification or deletion on both sides: keep ours.
		return nil
	case sameNoteBlob(bBlob, oBlob):
		// Local unchanged, remote changed: adopt theirs.
		return adoptRecordOnResult(ctx, resultTree, id, rRec, hasR)
	}

	// Conflicting 3-way note change.
	switch strategy {
	case StrategyOurs:
		return nil
	case StrategyTheirs:
		return adoptRecordOnResult(ctx, resultTree, id, rRec, hasR)
	case StrategyUnion:
		return resultTree.insertNote(ctx, id, rBlob, hasR && rRec.fromTree, CombineConcatenate)
	case StrategyCatSortUniq:
		return resultTree.insertNote(ctx, id, rBlob, hasR && rRec.fromTree, CombineCatSortUniq)
	case StrategyManual:
		if err := clearResultNote(ctx, resultTree, id); err != nil {
			return err
		}
		*conflicts = append(*conflicts, NoteConflict{
			AnnotatedID: id,
			Base:        makeNoteSide(bBlob),
			Ours:        makeNoteSide(oBlob),
			Theirs:      makeNoteSide(rBlob),
		})
		conflictBlobs[id] = conflictBlobTriple{
			base:   bBlob,
			ours:   oBlob,
			theirs: rBlob,
		}
		return nil
	default:
		return &UnknownMergeStrategyError{Strategy: strategy.String()}
	}
}

func clearResultNote(ctx context.Context, resultTree *Tree, id object.ID) error {
	if err := resultTree.unpackForID(ctx, id); err != nil {
		return err
	}
	resultTree.deleteNote(id)
	return nil
}

func adoptRecordOnResult(ctx context.Context, resultTree *Tree, id object.ID, rRec noteRecord, hasR bool) error {
	if !hasR || rRec.blob == nil {
		return clearResultNote(ctx, resultTree, id)
	}
	return resultTree.insertNote(ctx, id, rRec.blob, rRec.fromTree, CombineOverwrite)
}

type nnTrieNode struct {
	leaf     *nonNoteRecord
	children map[string]*nnTrieNode
}

func buildNNTrie(records []nonNoteRecord) *nnTrieNode {
	root := &nnTrieNode{}
	for i := range records {
		rec := records[i]
		parts := strings.Split(rec.info.Path, "/")
		cur := root
		for _, comp := range parts {
			if cur.children == nil {
				cur.children = make(map[string]*nnTrieNode)
			}
			next := cur.children[comp]
			if next == nil {
				next = &nnTrieNode{}
				cur.children[comp] = next
			}
			cur = next
		}
		cp := rec
		cur.leaf = &cp
	}
	return root
}

func isNNDir(node *nnTrieNode) bool {
	if node == nil {
		return false
	}
	if len(node.children) > 0 {
		return true
	}
	return node.leaf != nil && node.leaf.info.Mode == object.ModeDir
}

func sameNNRec(a, b *nonNoteRecord) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.info.Mode == b.info.Mode && a.info.ID == b.info.ID
}

func makeNonNoteSide(rec *nonNoteRecord) NonNoteSide {
	if rec == nil {
		return NonNoteSide{}
	}
	return NonNoteSide{
		Mode: rec.info.Mode,
		ID:   rec.info.ID,
	}
}

func makeConflictEntry(format object.Format, path string, rec *nonNoteRecord) (object.Entry, error) {
	if rec == nil {
		return nil, nil
	}
	compName := path[strings.LastIndexByte(path, '/')+1:]
	return makeNonNoteEntry(format, compName, *rec)
}

func expandNNDir(ctx context.Context, format object.Format, dirPath string, node *nnTrieNode) (map[string]*nnTrieNode, error) {
	if node == nil {
		return nil, nil
	}
	out := make(map[string]*nnTrieNode, len(node.children))
	maps.Copy(out, node.children)
	if node.leaf != nil && node.leaf.info.Mode == object.ModeDir {
		tr, ok := node.leaf.target.(object.Tree)
		if !ok || tr == nil {
			return nil, &object.CapabilityUnavailableError{
				Capability: "object.Tree",
				Subject:    node.leaf.info.ID.String(),
			}
		}
		entries, err := tr.Entries(ctx)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			target, err := extractNonNoteTarget(format, e)
			if err != nil {
				return nil, err
			}
			mode := e.Mode()
			if mode == object.ModeDeprecatedGroupWritable {
				mode = object.ModeRegular
			}
			rec := &nonNoteRecord{
				info: NonNote{
					Path: dirPath + "/" + e.Name(),
					Mode: mode,
					ID:   e.TargetID(),
				},
				target:   target,
				fromTree: node.leaf.fromTree,
			}
			if existing := out[e.Name()]; existing != nil {
				existing.leaf = rec
			} else {
				out[e.Name()] = &nnTrieNode{leaf: rec}
			}
		}
	}
	return out, nil
}

func materializeNNSubtree(ctx context.Context, format object.Format, path string, node *nnTrieNode) (*nonNoteRecord, error) {
	if node == nil {
		return nil, nil
	}
	if len(node.children) == 0 {
		return node.leaf, nil
	}
	kids, err := expandNNDir(ctx, format, path, node)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(kids))
	for name := range kids {
		names = append(names, name)
	}
	slices.Sort(names)

	entries := make([]object.Entry, 0, len(names))
	for _, name := range names {
		childMat, err := materializeNNSubtree(ctx, format, path+"/"+name, kids[name])
		if err != nil {
			return nil, err
		}
		if childMat == nil {
			continue
		}
		entry, err := makeNonNoteEntry(format, name, *childMat)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	builtTree, err := object.NewTree(ctx, format, entries)
	if err != nil {
		return nil, err
	}
	return &nonNoteRecord{
		info: NonNote{
			Path: path,
			Mode: object.ModeDir,
			ID:   builtTree.ID(),
		},
		target:   builtTree,
		fromTree: false,
	}, nil
}

func appendNNSubtreeRecords(dst *[]nonNoteRecord, node *nnTrieNode) {
	if node == nil {
		return
	}
	if node.leaf != nil && len(node.children) == 0 {
		*dst = append(*dst, *node.leaf)
		return
	}
	names := make([]string, 0, len(node.children))
	for name := range node.children {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		appendNNSubtreeRecords(dst, node.children[name])
	}
}

func mergeNonNotes(
	ctx context.Context,
	format object.Format,
	bList, oList, rList []nonNoteRecord,
) ([]nonNoteRecord, []NonNoteConflict, map[string]conflictEntryTriple, error) {
	if len(bList) == 0 && len(oList) == 0 && len(rList) == 0 {
		return nil, nil, nil, nil
	}
	bRoot := buildNNTrie(bList)
	oRoot := buildNNTrie(oList)
	rRoot := buildNNTrie(rList)

	var merged []nonNoteRecord
	var conflicts []NonNoteConflict
	conflictEntries := make(map[string]conflictEntryTriple)
	if err := mergeNNChildren(ctx, format, "", bRoot.children, oRoot.children, rRoot.children, &merged, &conflicts, conflictEntries); err != nil {
		return nil, nil, nil, err
	}
	slices.SortFunc(merged, func(a, b nonNoteRecord) int {
		return strings.Compare(a.info.Path, b.info.Path)
	})
	slices.SortFunc(conflicts, func(a, b NonNoteConflict) int {
		return strings.Compare(a.Path, b.Path)
	})
	if len(conflictEntries) == 0 {
		conflictEntries = nil
	}
	return merged, conflicts, conflictEntries, nil
}

func mergeNNChildren(
	ctx context.Context,
	format object.Format,
	prefix string,
	bKids, oKids, rKids map[string]*nnTrieNode,
	merged *[]nonNoteRecord,
	conflicts *[]NonNoteConflict,
	conflictEntries map[string]conflictEntryTriple,
) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	nameSet := make(map[string]struct{}, len(bKids)+len(oKids)+len(rKids))
	for name := range bKids {
		nameSet[name] = struct{}{}
	}
	for name := range oKids {
		nameSet[name] = struct{}{}
	}
	for name := range rKids {
		nameSet[name] = struct{}{}
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		subPath := name
		if prefix != "" {
			subPath = prefix + "/" + name
		}
		b := bKids[name]
		o := oKids[name]
		r := rKids[name]
		if err := mergeNNPath(ctx, format, subPath, b, o, r, merged, conflicts, conflictEntries); err != nil {
			return err
		}
	}
	return nil
}

func leafRecordOf(node *nnTrieNode) *nonNoteRecord {
	if node == nil {
		return nil
	}
	return node.leaf
}

func hasVirtualChildren(node *nnTrieNode) bool {
	return node != nil && len(node.children) > 0
}

func recordNonNoteConflict(
	format object.Format,
	path string,
	bRec, oRec, rRec *nonNoteRecord,
	conflicts *[]NonNoteConflict,
	conflictEntries map[string]conflictEntryTriple,
) error {
	bEntry, err := makeConflictEntry(format, path, bRec)
	if err != nil {
		return err
	}
	oEntry, err := makeConflictEntry(format, path, oRec)
	if err != nil {
		return err
	}
	rEntry, err := makeConflictEntry(format, path, rRec)
	if err != nil {
		return err
	}
	*conflicts = append(*conflicts, NonNoteConflict{
		Path:   path,
		Base:   makeNonNoteSide(bRec),
		Ours:   makeNonNoteSide(oRec),
		Theirs: makeNonNoteSide(rRec),
	})
	conflictEntries[path] = conflictEntryTriple{
		base:   bEntry,
		ours:   oEntry,
		theirs: rEntry,
	}
	return nil
}

func mergeNNPath(
	ctx context.Context,
	format object.Format,
	path string,
	b, o, r *nnTrieNode,
	merged *[]nonNoteRecord,
	conflicts *[]NonNoteConflict,
	conflictEntries map[string]conflictEntryTriple,
) error {
	if !hasVirtualChildren(b) && !hasVirtualChildren(o) && !hasVirtualChildren(r) {
		bLeaf := leafRecordOf(b)
		oLeaf := leafRecordOf(o)
		rLeaf := leafRecordOf(r)
		switch {
		case sameNNRec(bLeaf, rLeaf):
			if oLeaf != nil {
				*merged = append(*merged, *oLeaf)
			}
			return nil
		case sameNNRec(oLeaf, rLeaf):
			if oLeaf != nil {
				*merged = append(*merged, *oLeaf)
			}
			return nil
		case sameNNRec(bLeaf, oLeaf):
			if rLeaf != nil {
				*merged = append(*merged, *rLeaf)
			}
			return nil
		}
	}

	if isNNDir(b) || isNNDir(o) || isNNDir(r) {
		allDirs := (b == nil || isNNDir(b)) && (o == nil || isNNDir(o)) && (r == nil || isNNDir(r))
		if allDirs {
			bSub, err := expandNNDir(ctx, format, path, b)
			if err != nil {
				return err
			}
			oSub, err := expandNNDir(ctx, format, path, o)
			if err != nil {
				return err
			}
			rSub, err := expandNNDir(ctx, format, path, r)
			if err != nil {
				return err
			}
			return mergeNNChildren(ctx, format, path, bSub, oSub, rSub, merged, conflicts, conflictEntries)
		}

		// File vs directory across sides: materialize directory representations
		// to check 3-way side equality before recording a conflict.
		bMat, err := materializeNNSubtree(ctx, format, path, b)
		if err != nil {
			return err
		}
		oMat, err := materializeNNSubtree(ctx, format, path, o)
		if err != nil {
			return err
		}
		rMat, err := materializeNNSubtree(ctx, format, path, r)
		if err != nil {
			return err
		}
		switch {
		case sameNNRec(bMat, rMat):
			appendNNSubtreeRecords(merged, o)
			return nil
		case sameNNRec(oMat, rMat):
			appendNNSubtreeRecords(merged, o)
			return nil
		case sameNNRec(bMat, oMat):
			appendNNSubtreeRecords(merged, r)
			return nil
		}

		if err := recordNonNoteConflict(format, path, bMat, oMat, rMat, conflicts, conflictEntries); err != nil {
			return err
		}
		appendNNSubtreeRecords(merged, o)
		return nil
	}

	// Conflicting non-directory leaf entries.
	bLeaf := leafRecordOf(b)
	oLeaf := leafRecordOf(o)
	rLeaf := leafRecordOf(r)
	if err := recordNonNoteConflict(format, path, bLeaf, oLeaf, rLeaf, conflicts, conflictEntries); err != nil {
		return err
	}
	if oLeaf != nil {
		*merged = append(*merged, *oLeaf)
	}
	return nil
}

// Resolve completes an in-process merge by applying explicit note and non-note
// conflict resolutions onto a clone of r.Tree(), returning
// [*IncompleteResolutionError] while leaving r unmutated if any conflict lacks
// an explicit resolution.
func (r *MergeResult) Resolve(ctx context.Context, res MergeResolutions) (*Tree, error) {
	assertContext(ctx)
	if r == nil || r.tree == nil {
		return nil, &InvalidOptionsError{
			Field:  "MergeResult",
			Reason: "nil MergeResult or partial Tree",
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	var missingNotes []object.ID
	expectedNotes := make(map[object.ID]struct{}, len(r.noteConflicts))
	for _, c := range r.noteConflicts {
		expectedNotes[c.AnnotatedID] = struct{}{}
		if _, ok := res.Notes[c.AnnotatedID]; !ok {
			missingNotes = append(missingNotes, c.AnnotatedID)
		}
	}

	var missingNonNotes []string
	expectedNonNotes := make(map[string]struct{}, len(r.nonNoteConflicts))
	for _, c := range r.nonNoteConflicts {
		expectedNonNotes[c.Path] = struct{}{}
		if _, ok := res.NonNotes[c.Path]; !ok {
			missingNonNotes = append(missingNonNotes, c.Path)
		}
	}

	if len(missingNotes) > 0 || len(missingNonNotes) > 0 {
		return nil, &IncompleteResolutionError{
			MissingNotes:    missingNotes,
			MissingNonNotes: missingNonNotes,
		}
	}

	for id := range res.Notes {
		if _, ok := expectedNotes[id]; !ok {
			return nil, &InvalidOptionsError{
				Field:  "Notes",
				Reason: fmt.Sprintf("object %s is not an unresolved note conflict", id),
			}
		}
	}
	for path := range res.NonNotes {
		if _, ok := expectedNonNotes[path]; !ok {
			return nil, &InvalidOptionsError{
				Field:  "NonNotes",
				Reason: fmt.Sprintf("path %q is not an unresolved non-note conflict", path),
			}
		}
	}

	// Validate all resolution payloads before mutating the cloned Tree.
	for _, c := range r.noteConflicts {
		blob := res.Notes[c.AnnotatedID]
		if blob != nil {
			if err := validateNoteBlob(r.format, blob); err != nil {
				return nil, err
			}
		}
	}

	for _, c := range r.nonNoteConflicts {
		entry := res.NonNotes[c.Path]
		if entry == nil {
			continue
		}
		parts, err := validateSlashPath(c.Path)
		if err != nil {
			return nil, err
		}
		if _, err := extractNonNoteTarget(r.format, entry); err != nil {
			return nil, err
		}
		if entry.Name() != "" && entry.Name() != parts[len(parts)-1] {
			return nil, &object.InvalidObjectError{
				Check:  "unencodableName",
				Field:  entry.Name(),
				Detail: "entry name does not match final conflict path component",
			}
		}
	}

	out := r.tree.Clone()
	for _, c := range r.noteConflicts {
		if blob := res.Notes[c.AnnotatedID]; blob != nil {
			if err := out.Set(ctx, c.AnnotatedID, blob, CombineOverwrite); err != nil {
				return nil, err
			}
		} else {
			if _, err := out.Remove(ctx, c.AnnotatedID, true); err != nil {
				return nil, err
			}
		}
	}

	for _, c := range r.nonNoteConflicts {
		entry := res.NonNotes[c.Path]
		if entry != nil {
			if err := out.PutNonNote(ctx, c.Path, entry); err != nil {
				return nil, err
			}
		} else {
			if _, err := out.RemoveNonNote(ctx, c.Path); err != nil {
				return nil, err
			}
		}
	}

	return out, nil
}
