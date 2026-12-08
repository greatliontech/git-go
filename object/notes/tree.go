package notes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// Entry pairs an annotated object ID with its note blob ID.
type Entry struct {
	AnnotatedID object.ID
	NoteID      object.ID
}

// NonNote describes a tree entry inside a notes tree that is not interpreted as
// a note or fanout directory.
type NonNote struct {
	Path string
	Mode object.Mode
	ID   object.ID
}

type nonNoteRecord struct {
	info     NonNote
	target   object.Object
	fromTree bool
}

type noteRecord struct {
	blob     object.Blob
	fromTree bool
}

type unloadedSubtree struct {
	prefixHex string
	depth     int
	entry     object.Entry
}

// BuildResult reports the in-memory notes tree constructed by [Tree.Build]
// alongside all newly synthesized objects in bottom-up dependency order.
type BuildResult struct {
	Root       object.Tree
	NewObjects []object.Object
	Empty      bool
}

// AddOptions configures [Tree.Add]. The zero value refuses overwriting an
// existing note and removes the note when prepared content is empty.
type AddOptions struct {
	Force      bool
	AllowEmpty bool
}

// DefaultAddOptions returns standard [AddOptions].
func DefaultAddOptions() AddOptions {
	return AddOptions{}
}

// AppendOptions configures [Tree.Append]. The zero value inserts no separator
// and removes the note when the resulting content is empty; use
// [DefaultAppendOptions] for standard LF-separated git notes append behavior.
type AppendOptions struct {
	AllowEmpty bool
	Separator  string
}

// DefaultAppendOptions returns the default [AppendOptions] (LF separator and
// AllowEmpty false).
func DefaultAppendOptions() AppendOptions {
	return AppendOptions{Separator: "\n"}
}

// CopyStatus classifies the per-pair outcome of [Tree.CopyBatch].
type CopyStatus uint8

const (
	// CopyNoOp reports that neither source nor destination carried a note.
	CopyNoOp CopyStatus = iota
	// CopyApplied reports that the source note was copied onto the destination.
	CopyApplied
	// CopyRemovedDestination reports that force-copying an absent source note
	// removed an existing destination note.
	CopyRemovedDestination
	// CopyRefusedExists reports that copying was refused because the destination
	// already carried a note and force overwrite was false.
	CopyRefusedExists
)

// Valid reports whether s is a defined [CopyStatus].
func (s CopyStatus) Valid() bool {
	return s <= CopyRefusedExists
}

// String returns the canonical name of s.
func (s CopyStatus) String() string {
	switch s {
	case CopyNoOp:
		return "noop"
	case CopyApplied:
		return "applied"
	case CopyRemovedDestination:
		return "removed_destination"
	case CopyRefusedExists:
		return "refused_exists"
	default:
		return fmt.Sprintf("CopyStatus(%d)", s)
	}
}

// CopyPair specifies one ordered (From, To) annotation copy target.
type CopyPair struct {
	From object.ID
	To   object.ID
}

// CopyOutcome reports the structured outcome of one [CopyPair] in
// [Tree.CopyBatch].
type CopyOutcome struct {
	From           object.ID
	To             object.ID
	Status         CopyStatus
	NoteID         object.ID
	ExistingNoteID object.ID
}

// Tree is an in-memory mutable notes tree backed by a Go map of loaded notes,
// a prefix-free map of lazy unloaded fanout subtrees, and sorted non-note
// retention.
//
// Invariants maintained across all operations:
//   - No two keys in unloaded are prefixes of one another.
//   - No loaded note in notes has a hex prefix present in unloaded.
//   - loadedByteCount and unloadedByteCount mirror the leading-byte counts of
//     notes and unloaded respectively.
type Tree struct {
	format            object.Format
	notes             map[object.ID]noteRecord
	unloaded          map[string]unloadedSubtree
	loadedByteCount   [256]int
	unloadedByteCount [256]int
	nonNotes          []nonNoteRecord
	fanoutPolicy      FanoutPolicy
}

type treeSnapshot struct {
	notes             map[object.ID]noteRecord
	unloaded          map[string]unloadedSubtree
	loadedByteCount   [256]int
	unloadedByteCount [256]int
	nonNotes          []nonNoteRecord
}

// New constructs an empty notes [Tree] for format.
func New(format object.Format) (*Tree, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	return &Tree{
		format:   format,
		notes:    make(map[object.ID]noteRecord),
		unloaded: make(map[string]unloadedSubtree),
	}, nil
}

// Open decodes the root level of root into a notes [Tree] for format, retaining
// 2-hex-digit subdirectories as lazy unloaded fanout subtrees. A nil root opens
// as an empty notes tree.
func Open(ctx context.Context, format object.Format, root object.Tree) (*Tree, error) {
	assertContext(ctx)
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if root != nil {
		if root.Format() != format {
			return nil, &object.FormatMismatchError{Expected: format, Actual: root.Format(), ID: root.ID()}
		}
		if root.ID().Format().Valid() && root.ID().Format() != format {
			return nil, &object.FormatMismatchError{Expected: format, Actual: root.ID().Format(), ID: root.ID()}
		}
		if root.Kind() != object.KindTree {
			return nil, &object.UnexpectedObjectTypeError{ID: root.ID(), Expected: object.KindTree, Actual: root.Kind()}
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	t := &Tree{
		format:   format,
		notes:    make(map[object.ID]noteRecord),
		unloaded: make(map[string]unloadedSubtree),
	}
	if root == nil {
		return t, nil
	}
	entries, err := root.Entries(ctx)
	if err != nil {
		return nil, err
	}
	if err := t.insertLoadedEntries(ctx, "", entries); err != nil {
		return nil, err
	}
	return t, nil
}

// Format returns the hash format of t.
func (t *Tree) Format() object.Format {
	if t == nil {
		return object.FormatUnset
	}
	return t.format
}

// SetFanoutPolicy configures the [FanoutPolicy] used by [Tree.Build]. Passing
// nil (or a nil [FanoutPolicyFunc]) restores [DefaultFanoutPolicy].
func (t *Tree) SetFanoutPolicy(policy FanoutPolicy) {
	if t == nil {
		return
	}
	t.fanoutPolicy = normFanoutPolicy(policy)
}

// Clone returns a deep copy of t whose subsequent mutations are isolated from t.
func (t *Tree) Clone() *Tree {
	if t == nil {
		return nil
	}
	return &Tree{
		format:            t.format,
		notes:             maps.Clone(t.notes),
		unloaded:          maps.Clone(t.unloaded),
		loadedByteCount:   t.loadedByteCount,
		unloadedByteCount: t.unloadedByteCount,
		nonNotes:          slices.Clone(t.nonNotes),
		fanoutPolicy:      t.fanoutPolicy,
	}
}

func (t *Tree) validateReceiver() error {
	if t == nil {
		return &object.InvalidIDError{Format: object.FormatUnset}
	}
	if !t.format.Valid() || t.notes == nil {
		return &object.InvalidIDError{Format: t.format}
	}
	return nil
}

func (t *Tree) snapshot() treeSnapshot {
	return treeSnapshot{
		notes:             maps.Clone(t.notes),
		unloaded:          maps.Clone(t.unloaded),
		loadedByteCount:   t.loadedByteCount,
		unloadedByteCount: t.unloadedByteCount,
		nonNotes:          slices.Clone(t.nonNotes),
	}
}

func (t *Tree) restore(snap treeSnapshot) {
	t.notes = snap.notes
	t.unloaded = snap.unloaded
	t.loadedByteCount = snap.loadedByteCount
	t.unloadedByteCount = snap.unloadedByteCount
	t.nonNotes = snap.nonNotes
}

func (t *Tree) putNote(id object.ID, rec noteRecord) {
	if _, existed := t.notes[id]; !existed {
		t.loadedByteCount[id.RawBytes()[0]]++
	}
	t.notes[id] = rec
}

func (t *Tree) deleteNote(id object.ID) bool {
	if _, existed := t.notes[id]; !existed {
		return false
	}
	delete(t.notes, id)
	t.loadedByteCount[id.RawBytes()[0]]--
	return true
}

func (t *Tree) addUnloaded(sub unloadedSubtree) {
	b0, _ := parseHexByte(sub.prefixHex[:2])
	if _, existed := t.unloaded[sub.prefixHex]; !existed {
		t.unloadedByteCount[b0]++
	}
	t.unloaded[sub.prefixHex] = sub
}

func (t *Tree) removeUnloaded(prefixHex string) (unloadedSubtree, bool) {
	sub, ok := t.unloaded[prefixHex]
	if !ok {
		return unloadedSubtree{}, false
	}
	delete(t.unloaded, prefixHex)
	b0, _ := parseHexByte(prefixHex[:2])
	t.unloadedByteCount[b0]--
	return sub, true
}

func (t *Tree) hasLoadedNoteWithPrefix(prefixHex string) bool {
	if len(t.notes) == 0 || len(prefixHex) < 2 {
		return false
	}
	b0, ok := parseHexByte(prefixHex[:2])
	if !ok || t.loadedByteCount[b0] == 0 {
		return false
	}
	if len(prefixHex) == 2 {
		return true
	}
	for id := range t.notes {
		if id.RawBytes()[0] == b0 && strings.HasPrefix(id.String(), prefixHex) {
			return true
		}
	}
	return false
}

func (t *Tree) hasUnloadedDescendant(prefixHex string) bool {
	if len(t.unloaded) == 0 || len(prefixHex) < 2 {
		return false
	}
	b0, ok := parseHexByte(prefixHex[:2])
	if !ok || t.unloadedByteCount[b0] == 0 {
		return false
	}
	for p := range t.unloaded {
		if len(p) > len(prefixHex) && strings.HasPrefix(p, prefixHex) {
			return true
		}
	}
	return false
}

func (t *Tree) hasUnloadedOverlapping(prefixHex string) bool {
	if len(t.unloaded) == 0 || len(prefixHex) < 2 {
		return false
	}
	b0, ok := parseHexByte(prefixHex[:2])
	if !ok || t.unloadedByteCount[b0] == 0 {
		return false
	}
	if _, exact := t.unloaded[prefixHex]; exact {
		return true
	}
	for d := 1; 2*d < len(prefixHex); d++ {
		if _, anc := t.unloaded[prefixHex[:2*d]]; anc {
			return true
		}
	}
	for p := range t.unloaded {
		if len(p) > len(prefixHex) && strings.HasPrefix(p, prefixHex) {
			return true
		}
	}
	return false
}

func (t *Tree) overlapsPrefix(prefixHex string) bool {
	return t.hasLoadedNoteWithPrefix(prefixHex) ||
		t.hasUnloadedOverlapping(prefixHex) ||
		t.hasNonNoteAtOrUnder(formatPrefixHexPath(prefixHex))
}

func (t *Tree) maxUnloadedDepth() int {
	maxD := 0
	for _, sub := range t.unloaded {
		if sub.depth > maxD {
			maxD = sub.depth
		}
	}
	return maxD
}

func (t *Tree) selectFanout(stats FanoutStats) int {
	if t.fanoutPolicy != nil {
		return clampFanout(t.fanoutPolicy.SelectFanout(stats), t.format)
	}
	return DefaultFanoutPolicy(stats)
}

func isRegularNoteMode(m object.Mode) bool {
	return m == object.ModeRegular || m == object.ModeExecutable || m == object.ModeDeprecatedGroupWritable
}

func resolveEntryBlob(format object.Format, e object.Entry) (object.Blob, error) {
	obj, ok := e.Object()
	if !ok || obj == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Blob",
			Subject:    e.TargetID().String(),
		}
	}
	if obj.Format() != format {
		return nil, &object.FormatMismatchError{Expected: format, Actual: obj.Format(), ID: obj.ID()}
	}
	if obj.Kind() != object.KindBlob {
		return nil, &object.UnexpectedObjectTypeError{ID: obj.ID(), Expected: object.KindBlob, Actual: obj.Kind()}
	}
	if obj.ID() != e.TargetID() {
		return nil, &object.InvalidObjectError{
			ID:     obj.ID(),
			Check:  "badTree",
			Field:  e.Name(),
			Detail: "entry target ID does not match bound blob ID",
		}
	}
	return obj, nil
}

func resolveEntryTree(format object.Format, e object.Entry) (object.Tree, error) {
	obj, ok := e.Object()
	if !ok || obj == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Tree",
			Subject:    e.TargetID().String(),
		}
	}
	if obj.Format() != format {
		return nil, &object.FormatMismatchError{Expected: format, Actual: obj.Format(), ID: obj.ID()}
	}
	if obj.Kind() != object.KindTree {
		return nil, &object.UnexpectedObjectTypeError{ID: obj.ID(), Expected: object.KindTree, Actual: obj.Kind()}
	}
	if obj.ID() != e.TargetID() {
		return nil, &object.InvalidObjectError{
			ID:     obj.ID(),
			Check:  "badTree",
			Field:  e.Name(),
			Detail: "entry target ID does not match bound tree ID",
		}
	}
	if tr, ok := obj.(object.Tree); ok {
		return tr, nil
	}
	lazyObj, err := object.NewLazyObject(obj.ID(), object.KindTree, obj, nil)
	if err != nil {
		return nil, err
	}
	return lazyObj.(object.Tree), nil
}

func validateTreeEntryCommon(format object.Format, e object.Entry) error {
	if e == nil {
		return &object.InvalidObjectError{Check: "badTree", Field: "entry", Detail: "nil tree entry"}
	}
	if e.Format().Valid() && e.Format() != format {
		return &object.FormatMismatchError{Expected: format, Actual: e.Format(), ID: e.TargetID()}
	}
	if e.TargetID().Format().Valid() && e.TargetID().Format() != format {
		return &object.FormatMismatchError{Expected: format, Actual: e.TargetID().Format(), ID: e.TargetID()}
	}
	if e.TargetID().IsAbsent() {
		return &object.InvalidObjectError{Check: "nullSha1", Field: e.Name(), Detail: "null or unset entry target ID"}
	}
	return nil
}

func extractNonNoteTarget(format object.Format, e object.Entry) (object.Object, error) {
	if err := validateTreeEntryCommon(format, e); err != nil {
		return nil, err
	}
	mode := e.Mode()
	if mode == object.ModeDeprecatedGroupWritable {
		mode = object.ModeRegular
	}
	if !mode.Valid() {
		return nil, &object.InvalidObjectError{Check: "badFilemode", Field: e.Name(), Detail: "invalid entry mode"}
	}
	if mode == object.ModeGitlink {
		if obj, hasObj := e.Object(); hasObj && obj != nil {
			return nil, &object.InvalidObjectError{Check: "badFilemode", Field: e.Name(), Detail: "gitlink entry must not carry bound object"}
		}
		return nil, nil
	}
	if mode == object.ModeDir {
		return resolveEntryTree(format, e)
	}
	return resolveEntryBlob(format, e)
}

func (t *Tree) putNonNote(rec nonNoteRecord) {
	if rec.info.Mode == object.ModeDeprecatedGroupWritable {
		rec.info.Mode = object.ModeRegular
	}
	idx, found := slices.BinarySearchFunc(t.nonNotes, rec.info.Path, func(cur nonNoteRecord, path string) int {
		return strings.Compare(cur.info.Path, path)
	})
	if found {
		t.nonNotes[idx] = rec
		return
	}
	t.nonNotes = slices.Insert(t.nonNotes, idx, rec)
}

func (t *Tree) unpackEntryInto(ctx context.Context, prefixHex string, entry object.Entry) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	subTree, err := resolveEntryTree(t.format, entry)
	if err != nil {
		return err
	}
	entries, err := subTree.Entries(ctx)
	if err != nil {
		return err
	}
	return t.insertLoadedEntries(ctx, prefixHex, entries)
}

func (t *Tree) unpackPrefix(ctx context.Context, prefixHex string) error {
	sub, ok := t.removeUnloaded(prefixHex)
	if !ok {
		return nil
	}
	return t.unpackEntryInto(ctx, sub.prefixHex, sub.entry)
}

func (t *Tree) unpackForID(ctx context.Context, id object.ID) error {
	if len(t.unloaded) == 0 {
		return nil
	}
	raw := id.RawBytes()
	if len(raw) == 0 || t.unloadedByteCount[raw[0]] == 0 {
		return nil
	}
	hexID := id.String()
	maxDepth := t.format.RawSize() - 1
	for d := 1; d <= maxDepth && t.unloadedByteCount[raw[0]] > 0; d++ {
		prefix := hexID[:2*d]
		if _, ok := t.unloaded[prefix]; ok {
			if err := t.unpackPrefix(ctx, prefix); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Tree) unpackAll(ctx context.Context) error {
	for len(t.unloaded) > 0 {
		if err := checkContext(ctx); err != nil {
			return err
		}
		prefixes := make([]string, 0, len(t.unloaded))
		for p := range t.unloaded {
			prefixes = append(prefixes, p)
		}
		slices.Sort(prefixes)
		for _, p := range prefixes {
			if err := t.unpackPrefix(ctx, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Tree) unpackSubtreesMatchingPathPrefix(ctx context.Context, path string) error {
	for len(t.unloaded) > 0 {
		if err := checkContext(ctx); err != nil {
			return err
		}
		var matching []string
		for p := range t.unloaded {
			subPath := formatPrefixHexPath(p)
			if path == subPath || strings.HasPrefix(path, subPath+"/") || strings.HasPrefix(subPath, path+"/") {
				matching = append(matching, p)
			}
		}
		if len(matching) == 0 {
			return nil
		}
		slices.Sort(matching)
		for _, p := range matching {
			if err := t.unpackPrefix(ctx, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Tree) insertNote(ctx context.Context, annotatedID object.ID, blob object.Blob, fromTree bool, combine CombineFunc) error {
	if combine == nil {
		combine = CombineOverwrite
	}
	if err := t.unpackForID(ctx, annotatedID); err != nil {
		return err
	}
	cur, exists := t.notes[annotatedID]
	if !exists {
		if blob == nil {
			return nil
		}
		t.putNote(annotatedID, noteRecord{blob: blob, fromTree: fromTree})
		return nil
	}
	if blob != nil && cur.blob.ID() == blob.ID() {
		return nil
	}
	combined, err := combine(ctx, t.format, cur.blob, blob)
	if err != nil {
		return err
	}
	if combined == nil {
		t.deleteNote(annotatedID)
		return nil
	}
	if err := validateNoteBlob(t.format, combined); err != nil {
		return err
	}
	nextFromTree := cur.fromTree
	if combined.ID() != cur.blob.ID() {
		nextFromTree = blob != nil && combined.ID() == blob.ID() && fromTree
	}
	t.putNote(annotatedID, noteRecord{blob: combined, fromTree: nextFromTree})
	return nil
}

func (t *Tree) insertLoadedSubtree(ctx context.Context, childPrefix string, depth int, e object.Entry) error {
	// Unpack any strict ancestor of childPrefix first to preserve tree load order.
	for d := 1; d < depth; d++ {
		anc := childPrefix[:2*d]
		if _, ok := t.unloaded[anc]; ok {
			if err := t.unpackPrefix(ctx, anc); err != nil {
				return err
			}
		}
	}
	// Duplicate-case sibling directory (e.g. "DE/" then "de/"): unpack existing first,
	// then unpack incoming so duplicate notes combine in tree order.
	if _, dup := t.unloaded[childPrefix]; dup {
		if err := t.unpackPrefix(ctx, childPrefix); err != nil {
			return err
		}
		return t.unpackEntryInto(ctx, childPrefix, e)
	}
	// Overlap with already-unpacked descendants, loaded notes, or loaded non-notes
	// (e.g. "DE/ad/", flat "AB...", or "AA/"+"Aa/"+"aa/" non-notes): unpack
	// immediately to keep unloaded disjoint and prefix-free.
	if t.hasUnloadedDescendant(childPrefix) ||
		t.hasLoadedNoteWithPrefix(childPrefix) ||
		t.hasNonNoteAtOrUnder(formatPrefixHexPath(childPrefix)) {
		return t.unpackEntryInto(ctx, childPrefix, e)
	}
	t.addUnloaded(unloadedSubtree{
		prefixHex: childPrefix,
		depth:     depth,
		entry:     e,
	})
	return nil
}

func (t *Tree) insertLoadedEntries(ctx context.Context, prefixHex string, entries []object.Entry) error {
	rawSize := t.format.RawSize()
	depth := len(prefixHex) / 2
	for _, e := range entries {
		if err := validateTreeEntryCommon(t.format, e); err != nil {
			return err
		}
		name := e.Name()
		mode := e.Mode()

		// Branch 1: exact remaining hex width for a leaf note.
		// At depth == rawSize-1, 2*(rawSize-depth) == 2, so any 2-char ModeDir at
		// depth rawSize-1 enters this branch, fails isRegularNoteMode, and becomes a
		// non-note (fanout never consumes the entire ID).
		if len(name) == 2*(rawSize-depth) {
			var rawBuf [object.SHA256RawSize]byte
			if isRegularNoteMode(mode) && decodeHexExact(rawBuf[:depth], prefixHex) && decodeHexExact(rawBuf[depth:rawSize], name) {
				blob, err := resolveEntryBlob(t.format, e)
				if err != nil {
					return err
				}
				annotatedID, err := object.IDFromRawBytes(t.format, rawBuf[:rawSize])
				if err != nil {
					return err
				}
				if err := t.insertNote(ctx, annotatedID, blob, true, CombineConcatenate); err != nil {
					return err
				}
				continue
			}
		} else if len(name) == 2 {
			// Branch 2: 2-hex-digit fanout directory.
			if _, isHex := parseHexByte(name); mode == object.ModeDir && isHex {
				if _, err := resolveEntryTree(t.format, e); err != nil {
					return err
				}
				childPrefix := prefixHex + strings.ToLower(name)
				if err := t.insertLoadedSubtree(ctx, childPrefix, depth+1, e); err != nil {
					return err
				}
				continue
			}
		}

		// Branch 3: retain as non-note.
		target, err := extractNonNoteTarget(t.format, e)
		if err != nil {
			return err
		}
		t.putNonNote(nonNoteRecord{
			info: NonNote{
				Path: formatNonNotePrefixPath(prefixHex, name),
				Mode: mode,
				ID:   e.TargetID(),
			},
			target:   target,
			fromTree: true,
		})
	}
	return nil
}

func (t *Tree) getRecord(ctx context.Context, annotatedID object.ID) (noteRecord, bool, error) {
	if err := object.AdmitLookup(ctx, t.format, annotatedID); err != nil {
		return noteRecord{}, false, err
	}
	if err := t.unpackForID(ctx, annotatedID); err != nil {
		return noteRecord{}, false, err
	}
	rec, ok := t.notes[annotatedID]
	return rec, ok, nil
}

// Get looks up the note blob attached to annotatedID, unpacking only fanout
// subtrees along annotatedID's prefix.
func (t *Tree) Get(ctx context.Context, annotatedID object.ID) (blob object.Blob, ok bool, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return nil, false, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	rec, found, err := t.getRecord(ctx, annotatedID)
	if err != nil || !found {
		return nil, false, err
	}
	return rec.blob, true, nil
}

// GetBytes reads and returns the raw note bytes attached to annotatedID.
func (t *Tree) GetBytes(ctx context.Context, annotatedID object.ID) (data []byte, ok bool, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return nil, false, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	rec, found, err := t.getRecord(ctx, annotatedID)
	if err != nil || !found {
		return nil, false, err
	}
	raw, err := readNoteBlobBytes(ctx, t.format, rec.blob)
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

// List returns all (AnnotatedID, NoteID) pairs in ascending AnnotatedID order,
// unpacking unloaded fanout subtrees as needed.
func (t *Tree) List(ctx context.Context) (out []Entry, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	if err := t.unpackAll(ctx); err != nil {
		return nil, err
	}
	if len(t.notes) == 0 {
		return nil, nil
	}
	out = make([]Entry, 0, len(t.notes))
	for id, rec := range t.notes {
		out = append(out, Entry{
			AnnotatedID: id,
			NoteID:      rec.blob.ID(),
		})
	}
	slices.SortFunc(out, func(a, b Entry) int {
		return object.CompareID(a.AnnotatedID, b.AnnotatedID)
	})
	return out, nil
}

// NonNotes returns all non-note entries retained in t in ascending path order,
// unpacking any unloaded fanout subtrees so non-notes nested inside 2-hex-digit
// directories are included.
func (t *Tree) NonNotes(ctx context.Context) (out []NonNote, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	if err := t.unpackAll(ctx); err != nil {
		return nil, err
	}
	out = make([]NonNote, len(t.nonNotes))
	for i, rec := range t.nonNotes {
		out[i] = rec.info
	}
	return out, nil
}

// NonNoteEntry looks up the non-note [object.Entry] at slash-separated path,
// unpacking any matching lazy fanout subtrees and traversing opaque non-note
// directories so results are independent of prior lazy-unpack state.
func (t *Tree) NonNoteEntry(ctx context.Context, path string) (entry object.Entry, ok bool, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return nil, false, err
	}
	parts, err := validateSlashPath(path)
	if err != nil {
		return nil, false, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, false, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	if err := t.unpackSubtreesMatchingPathPrefix(ctx, path); err != nil {
		return nil, false, err
	}

	idx, found := slices.BinarySearchFunc(t.nonNotes, path, func(cur nonNoteRecord, p string) int {
		return strings.Compare(cur.info.Path, p)
	})
	if found {
		e, err := makeNonNoteEntry(t.format, parts[len(parts)-1], t.nonNotes[idx])
		if err != nil {
			return nil, false, err
		}
		return e, true, nil
	}

	for i := 1; i < len(parts); i++ {
		ancPath := strings.Join(parts[:i], "/")
		ancIdx, ancFound := slices.BinarySearchFunc(t.nonNotes, ancPath, func(cur nonNoteRecord, p string) int {
			return strings.Compare(cur.info.Path, p)
		})
		if !ancFound {
			continue
		}
		cur := t.nonNotes[ancIdx]
		if cur.info.Mode != object.ModeDir {
			return nil, false, nil
		}
		tr, ok := cur.target.(object.Tree)
		if !ok || tr == nil {
			return nil, false, &object.CapabilityUnavailableError{
				Capability: "object.Tree",
				Subject:    cur.info.ID.String(),
			}
		}
		relPath := strings.Join(parts[i:], "/")
		lookedUp, err := object.LookupPath(ctx, tr, relPath)
		if err != nil {
			if errors.Is(err, object.ErrMissingField) {
				return nil, false, nil
			}
			return nil, false, err
		}
		if lookedUp.Mode() == object.ModeDeprecatedGroupWritable {
			obj, _ := lookedUp.Object()
			norm, nErr := object.NewEntry(lookedUp.Name(), object.ModeRegular, obj)
			if nErr != nil {
				return nil, false, nErr
			}
			return norm, true, nil
		}
		return lookedUp, true, nil
	}

	if !isFanoutDirPrefix(parts, t.format.RawSize()) {
		prefixSlash := path + "/"
		descIdx, _ := slices.BinarySearchFunc(t.nonNotes, prefixSlash, func(cur nonNoteRecord, p string) int {
			return strings.Compare(cur.info.Path, p)
		})
		if descIdx < len(t.nonNotes) && strings.HasPrefix(t.nonNotes[descIdx].info.Path, prefixSlash) {
			subDir := &buildDirNode{}
			for j := descIdx; j < len(t.nonNotes) && strings.HasPrefix(t.nonNotes[j].info.Path, prefixSlash); j++ {
				rel := strings.TrimPrefix(t.nonNotes[j].info.Path, prefixSlash)
				relParts := strings.Split(rel, "/")
				leafEntry, err := makeNonNoteEntry(t.format, relParts[len(relParts)-1], t.nonNotes[j])
				if err != nil {
					return nil, false, err
				}
				subDir.insertPath(relParts, leafEntry)
			}
			builtSub, err := subDir.buildTree(ctx, t.format, &buildCollector{})
			if err != nil {
				return nil, false, err
			}
			dirEntry, err := object.NewEntry(parts[len(parts)-1], object.ModeDir, builtSub)
			if err != nil {
				return nil, false, err
			}
			return dirEntry, true, nil
		}
	}

	return nil, false, nil
}

// Set installs or combines blob at annotatedID using combine (defaulting to
// [CombineOverwrite] when combine is nil). Passing a nil blob removes any
// existing annotation when combined via [CombineOverwrite].
func (t *Tree) Set(ctx context.Context, annotatedID object.ID, blob object.Blob, combine CombineFunc) (retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return err
	}
	if err := object.AdmitLookup(ctx, t.format, annotatedID); err != nil {
		return err
	}
	if err := validateNoteBlob(t.format, blob); err != nil {
		return err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	return t.insertNote(ctx, annotatedID, blob, false, combine)
}

// SetBytes constructs an in-memory note blob from data and installs it at
// annotatedID using [CombineOverwrite].
func (t *Tree) SetBytes(ctx context.Context, annotatedID object.ID, data []byte) (object.Blob, error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return nil, err
	}
	if err := object.AdmitLookup(ctx, t.format, annotatedID); err != nil {
		return nil, err
	}
	blob, err := object.NewBlob(ctx, t.format, object.NewBytesContent(data))
	if err != nil {
		return nil, err
	}
	if err := t.Set(ctx, annotatedID, blob, CombineOverwrite); err != nil {
		return nil, err
	}
	return blob, nil
}

// Add adds prepared note bytes to annotatedID, refusing an existing note with
// [*NoteExistsError] unless opts.Force is true, and removing any existing note
// when prepared is empty unless opts.AllowEmpty is true.
func (t *Tree) Add(ctx context.Context, annotatedID object.ID, prepared []byte, opts AddOptions) (changed bool, removed bool, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return false, false, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	existing, ok, err := t.getRecord(ctx, annotatedID)
	if err != nil {
		return false, false, err
	}
	if ok && !opts.Force {
		return false, false, &NoteExistsError{
			AnnotatedID:    annotatedID,
			ExistingNoteID: existing.blob.ID(),
		}
	}
	if len(prepared) == 0 && !opts.AllowEmpty {
		if !ok {
			return false, false, nil
		}
		t.deleteNote(annotatedID)
		return true, true, nil
	}
	blob, err := object.NewBlob(ctx, t.format, object.NewBytesContent(prepared))
	if err != nil {
		return false, false, err
	}
	if err := t.insertNote(ctx, annotatedID, blob, false, CombineOverwrite); err != nil {
		return false, false, err
	}
	return true, false, nil
}

// Append appends prepared note bytes to any existing note on annotatedID
// without re-cleaning the existing note bytes, inserting the normalized
// separator when both existing and prepared bytes are non-empty, or removing
// the note when the final bytes are empty and opts.AllowEmpty is false.
func (t *Tree) Append(ctx context.Context, annotatedID object.ID, prepared []byte, opts AppendOptions) (changed bool, removed bool, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return false, false, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	existing, ok, err := t.getRecord(ctx, annotatedID)
	if err != nil {
		return false, false, err
	}
	var final []byte
	if ok {
		prev, err := readNoteBlobBytes(ctx, t.format, existing.blob)
		if err != nil {
			return false, false, err
		}
		sep := NormalizeSeparator(opts.Separator)
		final = make([]byte, 0, len(prev)+len(sep)+len(prepared))
		final = append(final, prev...)
		if len(prev) > 0 && len(prepared) > 0 {
			final = append(final, sep...)
		}
		final = append(final, prepared...)
	} else {
		final = bytes.Clone(prepared)
	}
	if len(final) == 0 && !opts.AllowEmpty {
		if !ok {
			return false, false, nil
		}
		t.deleteNote(annotatedID)
		return true, true, nil
	}
	blob, err := object.NewBlob(ctx, t.format, object.NewBytesContent(final))
	if err != nil {
		return false, false, err
	}
	if err := t.insertNote(ctx, annotatedID, blob, false, CombineOverwrite); err != nil {
		return false, false, err
	}
	return true, false, nil
}

// Remove deletes the note attached to annotatedID, returning [*NoteNotFoundError]
// when absent and ignoreMissing is false.
func (t *Tree) Remove(ctx context.Context, annotatedID object.ID, ignoreMissing bool) (removed bool, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return false, err
	}
	if err := object.AdmitLookup(ctx, t.format, annotatedID); err != nil {
		return false, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	if err := t.unpackForID(ctx, annotatedID); err != nil {
		return false, err
	}
	if !t.deleteNote(annotatedID) {
		if ignoreMissing {
			return false, nil
		}
		return false, &NoteNotFoundError{AnnotatedID: annotatedID}
	}
	return true, nil
}

// Copy copies the note from fromID onto toID without deleting fromID, checking
// destination occupancy (unless force is true) before source existence to match
// git notes copy.
func (t *Tree) Copy(ctx context.Context, fromID, toID object.ID, force bool) (retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return err
	}
	if err := object.AdmitLookup(ctx, t.format, fromID); err != nil {
		return err
	}
	if err := object.AdmitLookup(ctx, t.format, toID); err != nil {
		return err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	toRec, hasTo, err := t.getRecord(ctx, toID)
	if err != nil {
		return err
	}
	if hasTo && !force {
		return &NoteExistsError{
			AnnotatedID:    toID,
			ExistingNoteID: toRec.blob.ID(),
		}
	}
	fromRec, hasFrom, err := t.getRecord(ctx, fromID)
	if err != nil {
		return err
	}
	if !hasFrom {
		return &NoteNotFoundError{AnnotatedID: fromID}
	}
	if fromID == toID {
		return nil
	}
	return t.insertNote(ctx, toID, fromRec.blob, fromRec.fromTree, CombineOverwrite)
}

// CopyBatch applies pairs in slice order using git notes copy --stdin rules:
// all operand IDs are validated before mutation, occupied destinations without
// force are recorded as [CopyRefusedExists] without aborting remaining pairs,
// and missing source notes succeed as [CopyNoOp] when destination is absent or
// remove destination ([CopyRemovedDestination]) when force is true.
func (t *Tree) CopyBatch(ctx context.Context, pairs []CopyPair, force bool) (outcomes []CopyOutcome, dirty bool, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return nil, false, err
	}
	for _, p := range pairs {
		if err := object.ValidateLookupID(t.format, p.From); err != nil {
			return nil, false, err
		}
		if err := object.ValidateLookupID(t.format, p.To); err != nil {
			return nil, false, err
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, false, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	outcomes = make([]CopyOutcome, 0, len(pairs))
	for _, p := range pairs {
		toRec, hasTo, err := t.getRecord(ctx, p.To)
		if err != nil {
			return nil, false, err
		}
		if !force && hasTo {
			outcomes = append(outcomes, CopyOutcome{
				From:           p.From,
				To:             p.To,
				Status:         CopyRefusedExists,
				ExistingNoteID: toRec.blob.ID(),
			})
			continue
		}
		fromRec, hasFrom, err := t.getRecord(ctx, p.From)
		if err != nil {
			return nil, false, err
		}
		switch {
		case hasFrom:
			if err := t.insertNote(ctx, p.To, fromRec.blob, fromRec.fromTree, CombineOverwrite); err != nil {
				return nil, false, err
			}
			dirty = true
			var existingID object.ID
			if hasTo {
				existingID = toRec.blob.ID()
			}
			outcomes = append(outcomes, CopyOutcome{
				From:           p.From,
				To:             p.To,
				Status:         CopyApplied,
				NoteID:         fromRec.blob.ID(),
				ExistingNoteID: existingID,
			})
		case hasTo:
			t.deleteNote(p.To)
			dirty = true
			outcomes = append(outcomes, CopyOutcome{
				From:           p.From,
				To:             p.To,
				Status:         CopyRemovedDestination,
				ExistingNoteID: toRec.blob.ID(),
			})
		default:
			outcomes = append(outcomes, CopyOutcome{
				From:   p.From,
				To:     p.To,
				Status: CopyNoOp,
			})
		}
	}
	return outcomes, dirty, nil
}

// Rewrite copies notes across pairs for history-rewriting commands (such as
// amend or rebase), combining onto occupied destinations with combine
// (defaulting to [CombineConcatenate] when nil). When the source lacks a note
// and the destination is also unannotated, the pair is skipped without marking
// dirty; when the source lacks a note and the destination is occupied, combine
// is invoked with incoming nil (matching git notes copy --for-rewrite).
func (t *Tree) Rewrite(ctx context.Context, pairs []CopyPair, combine CombineFunc) (dirty bool, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return false, err
	}
	for _, p := range pairs {
		if err := object.ValidateLookupID(t.format, p.From); err != nil {
			return false, err
		}
		if err := object.ValidateLookupID(t.format, p.To); err != nil {
			return false, err
		}
	}
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	if combine == nil {
		combine = CombineConcatenate
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	for _, p := range pairs {
		fromRec, hasFrom, err := t.getRecord(ctx, p.From)
		if err != nil {
			return false, err
		}
		if !hasFrom {
			_, hasTo, err := t.getRecord(ctx, p.To)
			if err != nil {
				return false, err
			}
			if !hasTo {
				continue
			}
			if err := t.insertNote(ctx, p.To, nil, false, combine); err != nil {
				return false, err
			}
			dirty = true
			continue
		}
		if err := t.insertNote(ctx, p.To, fromRec.blob, fromRec.fromTree, combine); err != nil {
			return false, err
		}
		dirty = true
	}
	return dirty, nil
}

// Prune checks existence of every annotated object via checker and removes
// annotations whose target objects are reported absent, returning the pruned
// annotated IDs in ascending order while leaving t unmutated when dryRun is
// true.
func (t *Tree) Prune(ctx context.Context, checker object.Checker, dryRun bool) (pruned []object.ID, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return nil, err
	}
	if checker == nil {
		return nil, &InvalidOptionsError{
			Field:  "Checker",
			Reason: "nil object.Checker",
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	scanTarget := t
	if dryRun {
		scanTarget = t.Clone()
	}
	entries, err := scanTarget.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		var exists bool
		if !entry.AnnotatedID.IsNull() {
			exists, err = checker.Has(ctx, entry.AnnotatedID)
			if err != nil {
				return nil, err
			}
		}
		if !exists {
			pruned = append(pruned, entry.AnnotatedID)
		}
	}
	if !dryRun {
		for _, id := range pruned {
			t.deleteNote(id)
		}
	}
	return pruned, nil
}

func validateSlashPath(path string) ([]string, error) {
	if path == "" {
		return nil, &object.InvalidObjectError{Check: "emptyName", Field: "name", Detail: "empty path"}
	}
	parts := strings.Split(path, "/")
	for _, comp := range parts {
		if comp == "" {
			return nil, &object.InvalidObjectError{Check: "emptyName", Field: "name", Detail: "empty path component"}
		}
		if strings.Contains(comp, "\x00") {
			return nil, &object.InvalidObjectError{Check: "unencodableName", Field: "name", Detail: "NUL in path component"}
		}
		if comp == "." {
			return nil, &object.InvalidObjectError{Check: "hasDot", Field: "name", Detail: "'.' path component"}
		}
		if comp == ".." {
			return nil, &object.InvalidObjectError{Check: "hasDotdot", Field: "name", Detail: "'..' path component"}
		}
	}
	return parts, nil
}

func (t *Tree) expandOneNonNoteDir(ctx context.Context, rec nonNoteRecord) ([]nonNoteRecord, error) {
	tr, ok := rec.target.(object.Tree)
	if !ok || tr == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Tree",
			Subject:    rec.info.ID.String(),
		}
	}
	entries, err := tr.Entries(ctx)
	if err != nil {
		return nil, err
	}
	children := make([]nonNoteRecord, 0, len(entries))
	for _, e := range entries {
		target, err := extractNonNoteTarget(t.format, e)
		if err != nil {
			return nil, err
		}
		mode := e.Mode()
		if mode == object.ModeDeprecatedGroupWritable {
			mode = object.ModeRegular
		}
		children = append(children, nonNoteRecord{
			info: NonNote{
				Path: rec.info.Path + "/" + e.Name(),
				Mode: mode,
				ID:   e.TargetID(),
			},
			target:   target,
			fromTree: rec.fromTree,
		})
	}
	return children, nil
}

func (t *Tree) expandNonNoteAncestorsForWrite(ctx context.Context, parts []string) error {
	for i := 1; i < len(parts); i++ {
		ancPath := strings.Join(parts[:i], "/")
		idx, found := slices.BinarySearchFunc(t.nonNotes, ancPath, func(cur nonNoteRecord, p string) int {
			return strings.Compare(cur.info.Path, p)
		})
		if !found {
			continue
		}
		cur := t.nonNotes[idx]
		if cur.info.Mode != object.ModeDir {
			t.nonNotes = slices.Delete(t.nonNotes, idx, idx+1)
			continue
		}
		children, err := t.expandOneNonNoteDir(ctx, cur)
		if err != nil {
			return err
		}
		t.nonNotes = slices.Delete(t.nonNotes, idx, idx+1)
		for _, child := range children {
			t.putNonNote(child)
		}
	}
	return nil
}

func isFanoutDirPrefix(parts []string, rawSize int) bool {
	if len(parts) == 0 || len(parts) >= rawSize {
		return false
	}
	for _, comp := range parts {
		if _, ok := parseHexByte(comp); !ok {
			return false
		}
	}
	return true
}

func canonicalFanoutPrefixHex(parts []string) string {
	var b strings.Builder
	b.Grow(2 * len(parts))
	for _, comp := range parts {
		b.WriteString(strings.ToLower(comp))
	}
	return b.String()
}

func (t *Tree) collectFanoutDirNonNotes(ctx context.Context, prefixHex string, dirTree object.Tree, out *[]nonNoteRecord) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	entries, err := dirTree.Entries(ctx)
	if err != nil {
		return err
	}
	rawSize := t.format.RawSize()
	depth := len(prefixHex) / 2
	for _, e := range entries {
		if err := validateTreeEntryCommon(t.format, e); err != nil {
			return err
		}
		name := e.Name()
		mode := e.Mode()

		if len(name) == 2*(rawSize-depth) {
			var tailBuf [object.SHA256RawSize]byte
			if isRegularNoteMode(mode) && decodeHexExact(tailBuf[:rawSize-depth], name) {
				return &object.InvalidObjectError{
					Check:  "badTree",
					Field:  formatNonNotePrefixPath(prefixHex, name),
					Detail: "regular hex note path inside non-note fanout directory",
				}
			}
		} else if len(name) == 2 {
			if _, isHex := parseHexByte(name); mode == object.ModeDir && isHex {
				subTree, err := resolveEntryTree(t.format, e)
				if err != nil {
					return err
				}
				if err := t.collectFanoutDirNonNotes(ctx, prefixHex+strings.ToLower(name), subTree, out); err != nil {
					return err
				}
				continue
			}
		}

		childTarget, err := extractNonNoteTarget(t.format, e)
		if err != nil {
			return err
		}
		normMode := mode
		if normMode == object.ModeDeprecatedGroupWritable {
			normMode = object.ModeRegular
		}
		*out = append(*out, nonNoteRecord{
			info: NonNote{
				Path: formatNonNotePrefixPath(prefixHex, name),
				Mode: normMode,
				ID:   e.TargetID(),
			},
			target:   childTarget,
			fromTree: false,
		})
	}
	return nil
}

// PutNonNote inserts or replaces a non-note entry at slash-separated path.
func (t *Tree) PutNonNote(ctx context.Context, path string, entry object.Entry) (retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return err
	}
	parts, err := validateSlashPath(path)
	if err != nil {
		return err
	}
	target, err := extractNonNoteTarget(t.format, entry)
	if err != nil {
		return err
	}
	if entry.Name() != "" && entry.Name() != parts[len(parts)-1] {
		return &object.InvalidObjectError{
			Check:  "unencodableName",
			Field:  entry.Name(),
			Detail: "entry name does not match final path component",
		}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()

	if entry.Mode() == object.ModeDir && isFanoutDirPrefix(parts, t.format.RawSize()) {
		prefixHex := canonicalFanoutPrefixHex(parts)
		canonPath := formatPrefixHexPath(prefixHex)
		if err := t.unpackSubtreesMatchingPathPrefix(ctx, canonPath); err != nil {
			return err
		}
		if path != canonPath {
			if err := t.unpackSubtreesMatchingPathPrefix(ctx, path); err != nil {
				return err
			}
		}
		if err := t.expandNonNoteAncestorsForWrite(ctx, strings.Split(canonPath, "/")); err != nil {
			return err
		}
		if path != canonPath {
			if err := t.expandNonNoteAncestorsForWrite(ctx, parts); err != nil {
				return err
			}
		}
		var expanded []nonNoteRecord
		if err := t.collectFanoutDirNonNotes(ctx, prefixHex, target.(object.Tree), &expanded); err != nil {
			return err
		}
		canonSlash := canonPath + "/"
		pathSlash := path + "/"
		t.nonNotes = slices.DeleteFunc(t.nonNotes, func(cur nonNoteRecord) bool {
			return cur.info.Path == canonPath || strings.HasPrefix(cur.info.Path, canonSlash) ||
				cur.info.Path == path || strings.HasPrefix(cur.info.Path, pathSlash)
		})
		for _, rec := range expanded {
			t.putNonNote(rec)
		}
		return nil
	}

	if err := t.unpackSubtreesMatchingPathPrefix(ctx, path); err != nil {
		return err
	}
	if err := t.expandNonNoteAncestorsForWrite(ctx, parts); err != nil {
		return err
	}
	prefixSlash := path + "/"
	t.nonNotes = slices.DeleteFunc(t.nonNotes, func(cur nonNoteRecord) bool {
		return strings.HasPrefix(cur.info.Path, prefixSlash)
	})
	mode := entry.Mode()
	if mode == object.ModeDeprecatedGroupWritable {
		mode = object.ModeRegular
	}
	t.putNonNote(nonNoteRecord{
		info: NonNote{
			Path: path,
			Mode: mode,
			ID:   entry.TargetID(),
		},
		target:   target,
		fromTree: false,
	})
	return nil
}

// RemoveNonNote deletes any non-note entry at exact slash-separated path (or
// subtree rooted at path).
func (t *Tree) RemoveNonNote(ctx context.Context, path string) (removed bool, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return false, err
	}
	parts, err := validateSlashPath(path)
	if err != nil {
		return false, err
	}
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	if err := t.unpackSubtreesMatchingPathPrefix(ctx, path); err != nil {
		return false, err
	}
	for i := 1; i < len(parts); i++ {
		ancPath := strings.Join(parts[:i], "/")
		idx, found := slices.BinarySearchFunc(t.nonNotes, ancPath, func(cur nonNoteRecord, p string) int {
			return strings.Compare(cur.info.Path, p)
		})
		if !found {
			continue
		}
		cur := t.nonNotes[idx]
		if cur.info.Mode != object.ModeDir {
			return false, nil
		}
		tr, ok := cur.target.(object.Tree)
		if !ok || tr == nil {
			return false, &object.CapabilityUnavailableError{
				Capability: "object.Tree",
				Subject:    cur.info.ID.String(),
			}
		}
		relPath := strings.Join(parts[i:], "/")
		if _, err := object.LookupPath(ctx, tr, relPath); err != nil {
			if errors.Is(err, object.ErrMissingField) {
				return false, nil
			}
			return false, err
		}
		children, err := t.expandOneNonNoteDir(ctx, cur)
		if err != nil {
			return false, err
		}
		t.nonNotes = slices.Delete(t.nonNotes, idx, idx+1)
		for _, child := range children {
			t.putNonNote(child)
		}
	}
	prevLen := len(t.nonNotes)
	prefixSlash := path + "/"
	t.nonNotes = slices.DeleteFunc(t.nonNotes, func(cur nonNoteRecord) bool {
		return cur.info.Path == path || strings.HasPrefix(cur.info.Path, prefixSlash)
	})
	return len(t.nonNotes) < prevLen, nil
}

type emittedTreeItem struct {
	path      string
	entry     object.Entry
	newObject object.Object
}

type buildCollector struct {
	seenLeaf  map[object.ID]struct{}
	leafObjs  []object.Object
	seenTrees map[object.ID]struct{}
	treeObjs  []object.Object
}

func (c *buildCollector) addLeaf(obj object.Object) {
	if obj == nil {
		return
	}
	id := obj.ID()
	if _, ok := c.seenLeaf[id]; ok {
		return
	}
	if c.seenLeaf == nil {
		c.seenLeaf = make(map[object.ID]struct{})
	}
	c.seenLeaf[id] = struct{}{}
	c.leafObjs = append(c.leafObjs, obj)
}

func (c *buildCollector) addTree(tr object.Tree) {
	if tr == nil {
		return
	}
	id := tr.ID()
	if _, ok := c.seenTrees[id]; ok {
		return
	}
	if c.seenTrees == nil {
		c.seenTrees = make(map[object.ID]struct{})
	}
	c.seenTrees[id] = struct{}{}
	c.treeObjs = append(c.treeObjs, tr)
}

func (c *buildCollector) addNewObjectGraph(ctx context.Context, obj object.Object) error {
	if obj == nil || !object.HasInMemoryPayload(obj) {
		return nil
	}
	if obj.Kind() != object.KindTree {
		c.addLeaf(obj)
		return nil
	}
	tr, ok := obj.(object.Tree)
	if !ok {
		return nil
	}
	entries, err := tr.Entries(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if childObj, hasObj := e.Object(); hasObj && childObj != nil {
			if err := c.addNewObjectGraph(ctx, childObj); err != nil {
				return err
			}
		}
	}
	c.addTree(tr)
	return nil
}

type buildDirNode struct {
	directEntries []object.Entry
	subdirs       map[string]*buildDirNode
}

func (d *buildDirNode) insertPath(parts []string, leaf object.Entry) {
	cur := d
	for _, comp := range parts[:len(parts)-1] {
		if cur.subdirs == nil {
			cur.subdirs = make(map[string]*buildDirNode)
		}
		next := cur.subdirs[comp]
		if next == nil {
			next = &buildDirNode{}
			cur.subdirs[comp] = next
		}
		cur = next
	}
	cur.directEntries = append(cur.directEntries, leaf)
}

func (d *buildDirNode) buildTree(ctx context.Context, format object.Format, collector *buildCollector) (object.Tree, error) {
	entries := slices.Clone(d.directEntries)
	if len(d.subdirs) > 0 {
		names := make([]string, 0, len(d.subdirs))
		for name := range d.subdirs {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			childTree, err := d.subdirs[name].buildTree(ctx, format, collector)
			if err != nil {
				return nil, err
			}
			dirEntry, err := object.NewEntry(name, object.ModeDir, childTree)
			if err != nil {
				return nil, err
			}
			entries = append(entries, dirEntry)
		}
	}
	tr, err := object.NewTree(ctx, format, entries)
	if err != nil {
		return nil, err
	}
	collector.addTree(tr)
	return tr, nil
}

func makeNonNoteEntry(format object.Format, compName string, rec nonNoteRecord) (object.Entry, error) {
	mode := rec.info.Mode
	if mode == object.ModeDeprecatedGroupWritable {
		mode = object.ModeRegular
	}
	if mode == object.ModeGitlink {
		return object.NewGitlink(format, compName, rec.info.ID)
	}
	return object.NewEntry(compName, mode, rec.target)
}

// Build constructs the notes [object.Tree] for t in memory using the active
// [FanoutPolicy] (or [DefaultFanoutPolicy]), reusing untouched fanout subtrees
// without reading their entries when their depth matches the target fanout and
// weaving retained non-note entries in path order (with generated notes taking
// precedence at identical paths).
func (t *Tree) Build(ctx context.Context) (res BuildResult, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return BuildResult{}, err
	}
	if err := checkContext(ctx); err != nil {
		return BuildResult{}, err
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()

	var targetFanout int
	for {
		if err := checkContext(ctx); err != nil {
			return BuildResult{}, err
		}
		stats := FanoutStats{
			Format:           t.format,
			LoadedNotes:      len(t.notes),
			UnloadedSubtrees: len(t.unloaded),
			MaxSubtreeDepth:  t.maxUnloadedDepth(),
		}
		targetFanout = t.selectFanout(stats)
		var toUnpack []string
		for prefixHex, sub := range t.unloaded {
			subPath := formatPrefixHexPath(prefixHex)
			if sub.depth != targetFanout || t.hasNonNoteAtOrUnder(subPath) || t.hasLoadedNoteWithPrefix(prefixHex) {
				toUnpack = append(toUnpack, prefixHex)
			}
		}
		if len(toUnpack) == 0 {
			break
		}
		slices.Sort(toUnpack)
		for _, prefixHex := range toUnpack {
			if err := t.unpackPrefix(ctx, prefixHex); err != nil {
				return BuildResult{}, err
			}
		}
	}

	noteItems := make([]emittedTreeItem, 0, len(t.unloaded)+len(t.notes))

	if len(t.unloaded) > 0 {
		prefixes := make([]string, 0, len(t.unloaded))
		for p := range t.unloaded {
			prefixes = append(prefixes, p)
		}
		slices.Sort(prefixes)
		for _, p := range prefixes {
			sub := t.unloaded[p]
			subPath := formatPrefixHexPath(sub.prefixHex)
			lastComp := sub.prefixHex[len(sub.prefixHex)-2:]
			entry := sub.entry
			if entry.Name() != lastComp {
				subTree, err := resolveEntryTree(t.format, sub.entry)
				if err != nil {
					return BuildResult{}, err
				}
				entry, err = object.NewEntry(lastComp, object.ModeDir, subTree)
				if err != nil {
					return BuildResult{}, err
				}
			}
			noteItems = append(noteItems, emittedTreeItem{
				path:  subPath,
				entry: entry,
			})
		}
	}

	if len(t.notes) > 0 {
		ids := make([]object.ID, 0, len(t.notes))
		for id := range t.notes {
			ids = append(ids, id)
		}
		slices.SortFunc(ids, object.CompareID)
		for _, id := range ids {
			rec := t.notes[id]
			notePath := formatFanoutPath(id.String(), targetFanout)
			lastComp := notePath[strings.LastIndexByte(notePath, '/')+1:]
			entry, err := object.NewEntry(lastComp, object.ModeRegular, rec.blob)
			if err != nil {
				return BuildResult{}, err
			}
			var newObj object.Object
			if !rec.fromTree && object.HasInMemoryPayload(rec.blob) {
				newObj = rec.blob
			}
			noteItems = append(noteItems, emittedTreeItem{
				path:      notePath,
				entry:     entry,
				newObject: newObj,
			})
		}
	}

	occupiedPaths := make(map[string]struct{}, len(noteItems))
	rootDir := &buildDirNode{}
	var collector buildCollector

	for _, item := range noteItems {
		occupiedPaths[item.path] = struct{}{}
		parts, err := validateSlashPath(item.path)
		if err != nil {
			return BuildResult{}, err
		}
		rootDir.insertPath(parts, item.entry)
		if item.newObject != nil {
			collector.addLeaf(item.newObject)
		}
	}

	for _, nn := range t.nonNotes {
		// Generated notes (and preserved fanout subtrees) take precedence over
		// a non-note at the exact same path.
		if _, dup := occupiedPaths[nn.info.Path]; dup {
			continue
		}
		parts, err := validateSlashPath(nn.info.Path)
		if err != nil {
			return BuildResult{}, err
		}
		nnEntry, err := makeNonNoteEntry(t.format, parts[len(parts)-1], nn)
		if err != nil {
			return BuildResult{}, err
		}
		rootDir.insertPath(parts, nnEntry)
		if !nn.fromTree && nn.target != nil {
			if err := collector.addNewObjectGraph(ctx, nn.target); err != nil {
				return BuildResult{}, err
			}
		}
	}

	isEmpty := len(rootDir.directEntries) == 0 && len(rootDir.subdirs) == 0
	builtRoot, err := rootDir.buildTree(ctx, t.format, &collector)
	if err != nil {
		return BuildResult{}, err
	}

	newObjects := make([]object.Object, 0, len(collector.leafObjs)+len(collector.treeObjs))
	newObjects = append(newObjects, collector.leafObjs...)
	newObjects = append(newObjects, collector.treeObjs...)
	return BuildResult{
		Root:       builtRoot,
		NewObjects: newObjects,
		Empty:      isEmpty,
	}, nil
}

// Persist builds the canonical notes [object.Tree] and persists all newly
// constructed blobs and subtrees to p in bottom-up dependency order.
func (t *Tree) Persist(ctx context.Context, p object.Persister) (root object.Tree, retErr error) {
	assertContext(ctx)
	if err := t.validateReceiver(); err != nil {
		return nil, err
	}
	if p == nil {
		return nil, &InvalidOptionsError{
			Field:  "Persister",
			Reason: "nil object.Persister",
		}
	}
	snap := t.snapshot()
	defer func() {
		if retErr != nil {
			t.restore(snap)
		}
	}()
	res, err := t.Build(ctx)
	if err != nil {
		return nil, err
	}
	if len(res.NewObjects) > 0 {
		if err := p.Persist(ctx, res.NewObjects...); err != nil {
			return nil, err
		}
	}
	return res.Root, nil
}
