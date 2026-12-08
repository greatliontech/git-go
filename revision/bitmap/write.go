package bitmap

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/regex"
)

// DefaultXORSearchWindow is the default number of preceding ordinary entries
// evaluated for XOR compression during [Build].
const DefaultXORSearchWindow = 16

// SelectionMode chooses how [Build] determines the ordinary commits to bitmap.
type SelectionMode uint8

const (
	// SelectWindowed (the default) selects commits from [WriteOptions.Candidates]
	// using [WriteOptions.Selector] when non-nil or [SelectCommits] otherwise.
	SelectWindowed SelectionMode = 0
	// SelectExplicit bitmaps the exact commits listed in WriteOptions.SelectedCommits.
	SelectExplicit SelectionMode = 1
)

// Valid reports whether m is a defined [SelectionMode].
func (m SelectionMode) Valid() bool {
	return m == SelectWindowed || m == SelectExplicit
}

// String returns the human-readable name of m.
func (m SelectionMode) String() string {
	switch m {
	case SelectWindowed:
		return "windowed"
	case SelectExplicit:
		return "explicit"
	default:
		return fmt.Sprintf("SelectionMode(%d)", m)
	}
}

// ReferenceTip supplies one named reference and its direct target object ID for
// pseudo-merge candidate discovery during [Build].
type ReferenceTip struct {
	Name     string
	TargetID object.ID
}

// WriteOptions configures reachability bitmap generation in [Build] using plain
// scalar fields whose zero values mean literal false/0. Use [DefaultWriteOptions]
// for standard defaults.
type WriteOptions struct {
	Selection        SelectionMode
	Selector         CommitSelector
	Candidates       []CommitCandidate
	SelectedCommits  []object.ID
	PreferredCommits []object.ID
	ReusableCommits  []object.ID

	XORSearchWindow  int
	WriteHashCache   bool
	WriteLookupTable bool
	PathHashes       map[object.ID]uint32

	PseudoMergeGroups []PseudoMergeGroup
	References        []ReferenceTip
	RegexCompiler     regex.Compiler

	BaseFamily *Family
	Location   string
}

// DefaultWriteOptions returns [WriteOptions] initialized with standard defaults:
// windowed commit selection, [DefaultXORSearchWindow] (16) XOR lookback,
// HASH_CACHE enabled, and LOOKUP_TABLE disabled.
func DefaultWriteOptions() WriteOptions {
	return WriteOptions{
		Selection:        SelectWindowed,
		XORSearchWindow:  DefaultXORSearchWindow,
		WriteHashCache:   true,
		WriteLookupTable: false,
	}
}

// ValidateWriteOptions checks scalar and pseudo-merge group invariants on opts.
func ValidateWriteOptions(opts WriteOptions) error {
	if !opts.Selection.Valid() {
		return &InvalidOptionsError{
			Option: "Selection",
			Value:  fmt.Sprintf("%d", opts.Selection),
			Reason: "unknown bitmap commit selection mode",
		}
	}
	if opts.XORSearchWindow < 0 || opts.XORSearchWindow > MaxXOROffset {
		return &InvalidOptionsError{
			Option: "XORSearchWindow",
			Value:  fmt.Sprintf("%d", opts.XORSearchWindow),
			Reason: fmt.Sprintf("XOR search window must be in [0, %d]", MaxXOROffset),
		}
	}
	for _, g := range opts.PseudoMergeGroups {
		if err := ValidatePseudoMergeGroup(g); err != nil {
			return err
		}
	}
	return nil
}

// BuildResult holds the serialized bitmap bytes, decoded [File] and [Family],
// selected commit IDs, and pseudo-merge count produced by [Build].
type BuildResult struct {
	Bytes            []byte
	Checksum         object.ID
	TargetChecksum   object.ID
	File             *File
	Family           *Family
	SelectedCommits  []object.ID
	PseudoMergeCount uint32
}

// CollectTargetCandidates scans the tip layer of space using the authoritative
// object reader beneath source and returns a [CommitCandidate] for every commit
// in that target layer, marking commits in preferred as Preferred.
func CollectTargetCandidates(
	ctx context.Context,
	source object.Reader,
	space *PositionSpace,
	preferred []object.ID,
) ([]CommitCandidate, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if source == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bitmap.CollectTargetCandidates",
		}
	}
	if space == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.CollectTargetCandidates",
		}
	}
	format := space.Format()
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if f, ok := object.UnwrapAs[object.Formatter](source); ok && f.Format().Valid() && f.Format() != format {
		return nil, &object.FormatMismatchError{Expected: format, Actual: f.Format()}
	}
	if err := validateSuppliedIDSlice(format, preferred); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	prefSet := make(map[object.ID]struct{}, len(preferred))
	for _, id := range preferred {
		prefSet[id] = struct{}{}
	}

	auth := unwrapAuthoritativeReader(source)
	tipLayer := space.NumLayers() - 1
	info := space.Layer(tipLayer)
	var out []CommitCandidate

	for localIdx := uint32(0); localIdx < info.LocalCount; localIdx++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id, _ := space.IDAtLocalIndex(tipLayer, localIdx)
		obj, err := auth.Object(ctx, id)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if obj.Kind() != object.KindCommit {
			continue
		}
		c := object.BindReader(obj, auth).(object.Commit)
		sig, err := c.Committer(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		parents, err := c.Parents(ctx)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		_, isPref := prefSet[id]
		out = append(out, CommitCandidate{
			ID:            id,
			CommitterTime: sigTimestampUint64(sig.When.Seconds),
			ParentCount:   len(parents),
			Preferred:     isPref,
		})
	}
	return out, nil
}

func sigTimestampUint64(sec int64) uint64 {
	if sec < 0 {
		return 0
	}
	return uint64(sec)
}

func validateSuppliedIDSlice(format object.Format, ids []object.ID) error {
	for _, id := range ids {
		if id.IsSet() && id.Format() != format {
			return &object.FormatMismatchError{
				Expected: format,
				Actual:   id.Format(),
				ID:       id,
			}
		}
	}
	for _, id := range ids {
		if !id.IsSet() || id.IsNull() {
			return &object.InvalidLookupArgumentError{ID: id}
		}
	}
	return nil
}

// PreflightWriteOptions validates required capabilities, bitmap write options
// (including pseudo-merge pattern compilation and matcher capabilities), target
// hash format, supplied IDs (wrong-format before unset/null in deterministic
// order), and context cancellation according to canonical bitmap preflight
// precedence.
func PreflightWriteOptions(
	ctx context.Context,
	subject string,
	source object.Reader,
	format object.Format,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if subject == "" {
		subject = "bitmap.PreflightWriteOptions"
	}
	if source == nil {
		return &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    subject,
		}
	}
	if len(opts.PseudoMergeGroups) > 0 {
		comp := opts.RegexCompiler
		if fn, ok := comp.(regex.CompilerFunc); ok && fn == nil {
			comp = nil
		}
		if comp == nil {
			return &object.CapabilityUnavailableError{
				Capability: "regex.Compiler",
				Subject:    subject,
			}
		}
	}

	if err := ValidateWriteOptions(opts); err != nil {
		return err
	}
	if len(opts.PseudoMergeGroups) > 0 {
		if _, err := compilePseudoMergeGroupsForSubject(context.WithoutCancel(ctx), subject, opts.PseudoMergeGroups, opts.RegexCompiler); err != nil {
			return err
		}
	}

	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if f, ok := object.UnwrapAs[object.Formatter](source); ok {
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
	if opts.BaseFamily != nil && opts.BaseFamily.Format().Valid() && opts.BaseFamily.Format() != format {
		return &object.FormatMismatchError{
			Expected: format,
			Actual:   opts.BaseFamily.Format(),
		}
	}

	var pathHashKeys []object.ID
	if len(opts.PathHashes) > 0 {
		pathHashKeys = make([]object.ID, 0, len(opts.PathHashes))
		for id := range opts.PathHashes {
			pathHashKeys = append(pathHashKeys, id)
		}
		slices.SortFunc(pathHashKeys, func(a, b object.ID) int {
			if c := cmp.Compare(a.Format(), b.Format()); c != 0 {
				return c
			}
			return cmp.Compare(a.String(), b.String())
		})
	}

	// Pass 1 across all supplied IDs: wrong-format IDs first.
	checkFmt := func(id object.ID) error {
		if id.IsSet() && id.Format() != format {
			return &object.FormatMismatchError{
				Expected: format,
				Actual:   id.Format(),
				ID:       id,
			}
		}
		return nil
	}
	for _, c := range opts.Candidates {
		if err := checkFmt(c.ID); err != nil {
			return err
		}
	}
	for _, id := range opts.SelectedCommits {
		if err := checkFmt(id); err != nil {
			return err
		}
	}
	for _, id := range opts.PreferredCommits {
		if err := checkFmt(id); err != nil {
			return err
		}
	}
	for _, id := range opts.ReusableCommits {
		if err := checkFmt(id); err != nil {
			return err
		}
	}
	for _, ref := range opts.References {
		if err := checkFmt(ref.TargetID); err != nil {
			return err
		}
	}
	for _, id := range pathHashKeys {
		if err := checkFmt(id); err != nil {
			return err
		}
	}

	// Pass 2 across all supplied IDs: unset or null IDs as InvalidLookupArgumentError.
	checkSet := func(id object.ID) error {
		if !id.IsSet() || id.IsNull() {
			return &object.InvalidLookupArgumentError{ID: id}
		}
		return nil
	}
	for _, c := range opts.Candidates {
		if err := checkSet(c.ID); err != nil {
			return err
		}
	}
	for _, id := range opts.SelectedCommits {
		if err := checkSet(id); err != nil {
			return err
		}
	}
	for _, id := range opts.PreferredCommits {
		if err := checkSet(id); err != nil {
			return err
		}
	}
	for _, id := range opts.ReusableCommits {
		if err := checkSet(id); err != nil {
			return err
		}
	}
	for _, ref := range opts.References {
		if err := checkSet(ref.TargetID); err != nil {
			return err
		}
	}
	for _, id := range pathHashKeys {
		if err := checkSet(id); err != nil {
			return err
		}
	}

	return ctx.Err()
}

func preflightBuildInputs(
	ctx context.Context,
	source object.Reader,
	space *PositionSpace,
	opts WriteOptions,
) (object.Format, error) {
	if source == nil {
		return object.FormatUnset, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "bitmap.Build",
		}
	}
	if space == nil {
		return object.FormatUnset, &object.CapabilityUnavailableError{
			Capability: "bitmap.PositionSpace",
			Subject:    "bitmap.Build",
		}
	}
	format := space.Format()
	if err := PreflightWriteOptions(ctx, "bitmap.Build", source, format, opts); err != nil {
		return object.FormatUnset, err
	}

	if opts.BaseFamily != nil {
		wantBaseLayers := space.NumLayers() - 1
		if len(opts.BaseFamily.layers) != wantBaseLayers {
			return object.FormatUnset, &WritingRefusedError{
				Target: opts.Location,
				Reason: fmt.Sprintf("BaseFamily has %d layers, expected %d preceding layers", len(opts.BaseFamily.layers), wantBaseLayers),
			}
		}
		for i := range wantBaseLayers {
			bf := opts.BaseFamily.layers[i]
			li := space.Layer(i)
			if bf.TargetChecksum() != li.TargetChecksum || bf.BaseObjects() != li.BaseObjects || bf.LocalCount() != li.LocalCount {
				return object.FormatUnset, &WritingRefusedError{
					Target: opts.Location,
					Reason: fmt.Sprintf("BaseFamily layer %d does not match position space layer %d", i, i),
				}
			}
		}
	}

	return format, nil
}

type pendingOrdinaryEntry struct {
	commitID      object.ID
	commitIdxPos  uint32
	commitBitPos  uint32
	committerTime uint64
	reusable      bool
	closure       *WordSet
	fullEWAH      *ewah.Bitmap
	writeAs       *ewah.Bitmap
	xorOffset     uint8
	fileOffset    uint64
}

type builtPseudoMerge struct {
	commitsBM  *ewah.Bitmap
	objectsBM  *ewah.Bitmap
	memberBits []uint32
}

// Build constructs and validates a version-1 reachability bitmap buffer for the
// tip layer of space over authoritative objects read from source.
func Build(
	ctx context.Context,
	source object.Reader,
	space *PositionSpace,
	opts WriteOptions,
) (BuildResult, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	format, err := preflightBuildInputs(ctx, source, space, opts)
	if err != nil {
		return BuildResult{}, err
	}

	auth := unwrapAuthoritativeReader(source)
	tipLayer := space.NumLayers() - 1
	layerInfo := space.Layer(tipLayer)
	baseObjects := layerInfo.BaseObjects
	localCount := layerInfo.LocalCount
	totalObjects := layerInfo.TotalThroughLayer
	loc := opts.Location
	if loc == "" {
		loc = layerInfo.Location
	}

	// 1. Build the four type EWAH bitmaps over [baseObjects, totalObjects).
	commitsBM := ewah.New()
	treesBM := ewah.New()
	blobsBM := ewah.New()
	tagsBM := ewah.New()

	for localBit := uint32(0); localBit < localCount; localBit++ {
		if err := ctx.Err(); err != nil {
			return BuildResult{}, err
		}
		globalBit := baseObjects + localBit
		id, _ := space.IDAtBit(globalBit)
		obj, oErr := auth.Object(ctx, id)
		if oErr != nil {
			return BuildResult{}, object.AttachSourceErrorID(id, oErr)
		}
		var setErr error
		switch obj.Kind() {
		case object.KindCommit:
			setErr = commitsBM.Set(uint64(globalBit))
		case object.KindTree:
			setErr = treesBM.Set(uint64(globalBit))
		case object.KindBlob:
			setErr = blobsBM.Set(uint64(globalBit))
		case object.KindTag:
			setErr = tagsBM.Set(uint64(globalBit))
		default:
			return BuildResult{}, &WritingRefusedError{
				Target:   loc,
				ObjectID: id,
				Reason:   fmt.Sprintf("unsupported object kind %v in target", obj.Kind()),
			}
		}
		if setErr != nil {
			return BuildResult{}, &WritingRefusedError{
				Target:   loc,
				ObjectID: id,
				Reason:   setErr.Error(),
				Cause:    setErr,
			}
		}
	}

	// 2. Determine selected ordinary commits.
	prefSet := make(map[object.ID]struct{}, len(opts.PreferredCommits))
	for _, id := range opts.PreferredCommits {
		prefSet[id] = struct{}{}
	}
	reuseSet := make(map[object.ID]struct{}, len(opts.ReusableCommits))
	for _, id := range opts.ReusableCommits {
		reuseSet[id] = struct{}{}
	}

	var selectedIDs []object.ID
	switch opts.Selection {
	case SelectExplicit:
		seenExplicit := make(map[object.ID]struct{}, len(opts.SelectedCommits))
		for _, cid := range opts.SelectedCommits {
			if _, dup := seenExplicit[cid]; dup {
				continue
			}
			seenExplicit[cid] = struct{}{}
			selectedIDs = append(selectedIDs, cid)
		}
	case SelectWindowed:
		cands := make([]CommitCandidate, 0, len(opts.Candidates))
		seenCand := make(map[object.ID]int, len(opts.Candidates))
		for _, c := range opts.Candidates {
			if _, isPref := prefSet[c.ID]; isPref {
				c.Preferred = true
			}
			if idx, dup := seenCand[c.ID]; dup {
				if c.Preferred {
					cands[idx].Preferred = true
				}
				continue
			}
			seenCand[c.ID] = len(cands)
			cands = append(cands, c)
		}
		sel := opts.Selector
		if fn, ok := sel.(CommitSelectorFunc); ok && fn == nil {
			sel = nil
		}
		var chosen []CommitCandidate
		if sel != nil {
			chosen = sel.SelectCommits(cands)
		} else {
			chosen = SelectCommits(cands)
		}
		for _, c := range chosen {
			if c.ID.IsSet() && c.ID.Format() != format {
				return BuildResult{}, &object.FormatMismatchError{
					Expected: format,
					Actual:   c.ID.Format(),
					ID:       c.ID,
				}
			}
		}
		seenChosen := make(map[object.ID]struct{}, len(chosen))
		selectedIDs = make([]object.ID, 0, len(chosen))
		for _, c := range chosen {
			if !c.ID.IsSet() || c.ID.IsNull() {
				return BuildResult{}, &object.InvalidLookupArgumentError{ID: c.ID}
			}
			if _, dup := seenChosen[c.ID]; dup {
				continue
			}
			seenChosen[c.ID] = struct{}{}
			selectedIDs = append(selectedIDs, c.ID)
		}
	}

	if uint64(len(selectedIDs)) > math.MaxUint32 {
		return BuildResult{}, &WritingRefusedError{
			Target: loc,
			Field:  "EntryCount",
			Value:  uint64(len(selectedIDs)),
			Max:    math.MaxUint32,
			Reason: "selected commit count exceeds uint32",
		}
	}

	ordinary := make([]pendingOrdinaryEntry, len(selectedIDs))
	ordinaryByID := make(map[object.ID]struct{}, len(selectedIDs))

	for i, cid := range selectedIDs {
		if err := ctx.Err(); err != nil {
			return BuildResult{}, err
		}
		cLayer, localIdx, ok := space.LayerAndLocalIndex(cid)
		if !ok || cLayer != tipLayer {
			return BuildResult{}, &WritingRefusedError{
				Target:   loc,
				CommitID: cid,
				ObjectID: cid,
				Reason:   "selected commit lies outside bitmap target layer",
			}
		}
		globalIdx := baseObjects + localIdx
		globalBit, _ := space.BitPositionForIndex(globalIdx)
		if !commitsBM.Get(uint64(globalBit)) {
			return BuildResult{}, &WritingRefusedError{
				Target:   loc,
				CommitID: cid,
				ObjectID: cid,
				Reason:   "selected object is not a commit in target",
			}
		}
		cObj, oErr := auth.Object(ctx, cid)
		if oErr != nil {
			return BuildResult{}, object.AttachSourceErrorID(cid, oErr)
		}
		if cObj.Kind() != object.KindCommit {
			return BuildResult{}, &WritingRefusedError{
				Target:   loc,
				CommitID: cid,
				ObjectID: cid,
				Reason:   fmt.Sprintf("selected object %s is a %s, expected commit", cid, cObj.Kind()),
			}
		}
		cm := object.BindReader(cObj, auth).(object.Commit)
		sig, sErr := cm.Committer(ctx)
		if sErr != nil {
			return BuildResult{}, object.AttachSourceErrorID(cid, sErr)
		}
		_, reusable := reuseSet[cid]
		ordinary[i] = pendingOrdinaryEntry{
			commitID:      cid,
			commitIdxPos:  globalIdx,
			commitBitPos:  globalBit,
			committerTime: sigTimestampUint64(sig.When.Seconds),
			reusable:      reusable,
		}
		ordinaryByID[cid] = struct{}{}
	}

	// ascending committer time, preserving selection order for ties.
	slices.SortStableFunc(ordinary, func(a, b pendingOrdinaryEntry) int {
		return cmp.Compare(a.committerTime, b.committerTime)
	})

	// 3. Evaluate pseudo-merge groups when configured.
	var selectedPMs []SelectedPseudoMerge
	if len(opts.PseudoMergeGroups) > 0 && len(opts.References) > 0 {
		resolvedRefs, rErr := resolveRefsForPseudoMerges(ctx, auth, space, tipLayer, commitsBM, ordinaryByID, opts.References)
		if rErr != nil {
			return BuildResult{}, rErr
		}
		selectedPMs, err = SelectPseudoMerges(ctx, opts.PseudoMergeGroups, resolvedRefs, opts.RegexCompiler)
		if err != nil {
			return BuildResult{}, err
		}
	} else if len(opts.PseudoMergeGroups) > 0 {
		selectedPMs, err = SelectPseudoMerges(ctx, opts.PseudoMergeGroups, nil, opts.RegexCompiler)
		if err != nil {
			return BuildResult{}, err
		}
	}

	// 4. Compute full reachable closures (and optional path name-hashes) across
	// all ordinary commits and pseudo-merge member commits, refusing if any
	// reachable object lies outside [0, totalObjects).
	closureBuilder := newTargetClosureBuilder(auth, space, baseObjects, totalObjects, loc, opts.WriteHashCache, opts.PathHashes, blobsBM)

	for i := range ordinary {
		ws, cErr := closureBuilder.commitClosure(ctx, ordinary[i].commitID, ordinary[i].commitID)
		if cErr != nil {
			return BuildResult{}, cErr
		}
		fullBM, eErr := ws.ToEWAH()
		if eErr != nil {
			return BuildResult{}, eErr
		}
		ordinary[i].closure = ws
		ordinary[i].fullEWAH = fullBM
	}

	builtPMs := make([]builtPseudoMerge, 0, len(selectedPMs))
	for _, pm := range selectedPMs {
		if len(pm.Commits) == 0 {
			continue
		}
		memberWS := NewWordSet(int(totalObjects))
		unionWS := NewWordSet(int(totalObjects))
		memberBits := make([]uint32, 0, len(pm.Commits))

		for _, mcid := range pm.Commits {
			mLayer, mLocalIdx, ok := space.LayerAndLocalIndex(mcid)
			if !ok || mLayer != tipLayer {
				return BuildResult{}, &WritingRefusedError{
					Target:   loc,
					CommitID: mcid,
					ObjectID: mcid,
					Reason:   "pseudo-merge member commit lies outside bitmap target layer",
				}
			}
			mGlobalBit, _ := space.BitPositionForIndex(baseObjects + mLocalIdx)
			memberWS.Set(mGlobalBit)
			memberBits = append(memberBits, mGlobalBit)

			ws, cErr := closureBuilder.commitClosure(ctx, mcid, mcid)
			if cErr != nil {
				return BuildResult{}, cErr
			}
			unionWS.Or(ws)
		}
		slices.Sort(memberBits)
		memberBits = slices.Compact(memberBits)

		cBM, cErr := memberWS.ToEWAH()
		if cErr != nil {
			return BuildResult{}, cErr
		}
		oBM, oErr := unionWS.ToEWAH()
		if oErr != nil {
			return BuildResult{}, oErr
		}
		builtPMs = append(builtPMs, builtPseudoMerge{
			commitsBM:  cBM,
			objectsBM:  oBM,
			memberBits: memberBits,
		})
	}

	if uint64(len(builtPMs)) > math.MaxUint32 {
		return BuildResult{}, &WritingRefusedError{
			Target: loc,
			Field:  "PseudoMergeCount",
			Value:  uint64(len(builtPMs)),
			Max:    math.MaxUint32,
			Reason: "pseudo-merge count exceeds uint32",
		}
	}

	// 5. Compute XOR compression across up to opts.XORSearchWindow preceding ordinary entries.
	for i := range ordinary {
		bestBM := ordinary[i].fullEWAH
		bestWords := bestBM.WordCount()
		var bestDist uint8

		maxDist := min(i, opts.XORSearchWindow)
		for dist := 1; dist <= maxDist; dist++ {
			candBM := XOREWAH(ordinary[i].fullEWAH, ordinary[i-dist].fullEWAH)
			if candBM.WordCount() < bestWords {
				bestWords = candBM.WordCount()
				bestBM = candBM
				bestDist = uint8(dist)
			}
		}
		ordinary[i].writeAs = bestBM
		ordinary[i].xorOffset = bestDist
	}

	// 6. Serialize BITM v1 stream.
	var flags uint16 = FlagFullDAG
	if opts.WriteHashCache {
		flags |= FlagHashCache
	}
	if opts.WriteLookupTable {
		flags |= FlagLookupTable
	}
	if len(builtPMs) > 0 {
		flags |= FlagPseudoMerges
	}

	var buf bytes.Buffer
	rawSize := format.RawSize()
	var hdr [12]byte
	copy(hdr[0:4], Magic)
	binary.BigEndian.PutUint16(hdr[4:6], Version1)
	binary.BigEndian.PutUint16(hdr[6:8], flags)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(ordinary)))
	buf.Write(hdr[:])
	buf.Write(layerInfo.TargetChecksum.RawBytes())

	// Four type EWAHs: commits, trees, blobs, tags.
	buf.Write(commitsBM.Encode())
	buf.Write(treesBM.Encode())
	buf.Write(blobsBM.Encode())
	buf.Write(tagsBM.Encode())

	// E ordinary commit entries.
	for i := range ordinary {
		ordinary[i].fileOffset = uint64(buf.Len())
		var entHdr [6]byte
		binary.BigEndian.PutUint32(entHdr[0:4], ordinary[i].commitIdxPos)
		entHdr[4] = ordinary[i].xorOffset
		if ordinary[i].reusable {
			entHdr[5] = EntryFlagReuse
		}
		buf.Write(entHdr[:])
		buf.Write(ordinary[i].writeAs.Encode())
	}

	// Optional PSEUDO_MERGES section.
	if len(builtPMs) > 0 {
		if err := writePseudoMergeSection(&buf, builtPMs, loc); err != nil {
			return BuildResult{}, err
		}
	}

	// Optional LOOKUP_TABLE section.
	if opts.WriteLookupTable {
		writeLookupTableSection(&buf, ordinary)
	}

	// Optional HASH_CACHE section (localCount * 4 bytes in local OIDL order).
	if opts.WriteHashCache {
		var word [4]byte
		for localIdx := uint32(0); localIdx < localCount; localIdx++ {
			id, _ := space.IDAtLocalIndex(tipLayer, localIdx)
			binary.BigEndian.PutUint32(word[:], closureBuilder.nameHash(id))
			buf.Write(word[:])
		}
	}

	bodyBytes := buf.Bytes()
	checksum, err := pack.ComputeRawStreamDigest(format, bodyBytes)
	if err != nil {
		return BuildResult{}, err
	}
	outBytes := make([]byte, len(bodyBytes)+rawSize)
	copy(outBytes, bodyBytes)
	copy(outBytes[len(bodyBytes):], checksum.RawBytes())

	// Decode and validate our serialized File (and Family when all layers are available),
	// recording verified provenance against source's authoritative root.
	file, err := OpenLayerFileAt(space, tipLayer, outBytes, loc)
	if err != nil {
		return BuildResult{}, err
	}
	authRoot, hasOverlay, _ := inspectProvenanceRoot(ctx, format, auth)
	if !hasOverlay && authRoot != nil {
		file.markVerifiedForReader(authRoot)
	}

	var fam *Family
	if space.NumLayers() == 1 {
		fam, err = NewFamily(space, file)
		if err != nil {
			return BuildResult{}, err
		}
	} else if opts.BaseFamily != nil {
		allFiles := make([]*File, 0, space.NumLayers())
		allFiles = append(allFiles, opts.BaseFamily.Layers()...)
		allFiles = append(allFiles, file)
		fam, err = NewFamily(space, allFiles...)
		if err != nil {
			return BuildResult{}, err
		}
	}

	writtenOrder := make([]object.ID, len(ordinary))
	for i, ent := range ordinary {
		writtenOrder[i] = ent.commitID
	}

	return BuildResult{
		Bytes:            outBytes,
		Checksum:         checksum,
		TargetChecksum:   layerInfo.TargetChecksum,
		File:             file,
		Family:           fam,
		SelectedCommits:  writtenOrder,
		PseudoMergeCount: uint32(len(builtPMs)),
	}, nil
}

func resolveRefsForPseudoMerges(
	ctx context.Context,
	auth object.Reader,
	space *PositionSpace,
	tipLayer int,
	commitsBM *ewah.Bitmap,
	ordinaryByID map[object.ID]struct{},
	refs []ReferenceTip,
) ([]ResolvedRefCandidate, error) {
	baseObjects := space.Layer(tipLayer).BaseObjects
	out := make([]ResolvedRefCandidate, 0, len(refs))

	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		curID := ref.TargetID
		peelSeen := make(map[object.ID]struct{}, 4)
		var peeledCommit object.Commit
		validCommit := false

		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if _, cyc := peelSeen[curID]; cyc {
				break
			}
			peelSeen[curID] = struct{}{}

			obj, err := auth.Object(ctx, curID)
			if err != nil {
				if errors.Is(err, object.ErrNotFound) {
					break
				}
				return nil, object.AttachSourceErrorID(curID, err)
			}
			if obj.Kind() == object.KindTag {
				tagObj := object.BindReader(obj, auth).(object.Tag)
				target, tErr := tagObj.Target(ctx)
				if tErr != nil {
					if errors.Is(tErr, object.ErrNotFound) {
						break
					}
					return nil, object.AttachSourceErrorID(curID, tErr)
				}
				curID = target.ID()
				continue
			}
			if obj.Kind() == object.KindCommit {
				peeledCommit = object.BindReader(obj, auth).(object.Commit)
				validCommit = true
			}
			break
		}

		if !validCommit {
			continue
		}
		cid := peeledCommit.ID()
		cLayer, localIdx, ok := space.LayerAndLocalIndex(cid)
		if !ok || cLayer != tipLayer {
			continue
		}
		globalBit, _ := space.BitPositionForIndex(baseObjects + localIdx)
		if !commitsBM.Get(uint64(globalBit)) {
			continue
		}
		sig, sErr := peeledCommit.Committer(ctx)
		if sErr != nil {
			return nil, object.AttachSourceErrorID(cid, sErr)
		}
		_, hasOrd := ordinaryByID[cid]
		out = append(out, ResolvedRefCandidate{
			Name:              ref.Name,
			CommitID:          cid,
			CommitterTime:     sig.When.Seconds,
			HasOrdinaryBitmap: hasOrd,
		})
	}
	return out, nil
}

type targetClosureBuilder struct {
	auth          object.Reader
	space         *PositionSpace
	baseObjects   uint32
	totalObjects  uint32
	location      string
	recordHashes  bool
	tipBlobsBM    *ewah.Bitmap
	verifiedBlobs *WordSet

	commitClosures map[object.ID]*WordSet
	treeClosures   map[object.ID]*WordSet
	hashes         map[object.ID]uint32
}

func newTargetClosureBuilder(
	auth object.Reader,
	space *PositionSpace,
	baseObjects uint32,
	totalObjects uint32,
	location string,
	recordHashes bool,
	initialHashes map[object.ID]uint32,
	tipBlobsBM *ewah.Bitmap,
) *targetClosureBuilder {
	var hashes map[object.ID]uint32
	if recordHashes {
		hashes = make(map[object.ID]uint32, len(initialHashes)+int(space.Layer(space.NumLayers()-1).LocalCount))
		for id, h := range initialHashes {
			hashes[id] = h
		}
	}
	var verifiedBlobs *WordSet
	if baseObjects > 0 {
		verifiedBlobs = NewWordSet(int(baseObjects))
	}
	return &targetClosureBuilder{
		auth:           auth,
		space:          space,
		baseObjects:    baseObjects,
		totalObjects:   totalObjects,
		location:       location,
		recordHashes:   recordHashes,
		tipBlobsBM:     tipBlobsBM,
		verifiedBlobs:  verifiedBlobs,
		commitClosures: make(map[object.ID]*WordSet),
		treeClosures:   make(map[object.ID]*WordSet),
		hashes:         hashes,
	}
}

func (b *targetClosureBuilder) nameHash(id object.ID) uint32 {
	if b.hashes == nil {
		return 0
	}
	return b.hashes[id]
}

func (b *targetClosureBuilder) recordPath(id object.ID, path string) {
	if !b.recordHashes || path == "" {
		return
	}
	if _, exists := b.hashes[id]; exists {
		return
	}
	b.hashes[id] = NameHash(path)
}

func (b *targetClosureBuilder) bitInTarget(rootCommit, objID object.ID) (uint32, error) {
	bit, ok := b.space.BitPosition(objID)
	if !ok || bit >= b.totalObjects {
		return 0, &WritingRefusedError{
			Target:   b.location,
			CommitID: rootCommit,
			ObjectID: objID,
			Reason:   "reachable object lies outside bitmap target",
		}
	}
	return bit, nil
}

func (b *targetClosureBuilder) commitClosure(
	ctx context.Context,
	rootCommit object.ID,
	commitID object.ID,
) (*WordSet, error) {
	if cached, ok := b.commitClosures[commitID]; ok {
		return cached, nil
	}

	type frame struct {
		id       object.ID
		commit   object.Commit
		parents  []object.Commit
		expanded bool
	}

	stack := []frame{{id: commitID}}
	inStack := make(map[object.ID]bool)

	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		top := &stack[len(stack)-1]
		if _, ok := b.commitClosures[top.id]; ok {
			delete(inStack, top.id)
			stack = stack[:len(stack)-1]
			continue
		}

		if !top.expanded {
			if inStack[top.id] {
				return nil, &WritingRefusedError{
					Target:   b.location,
					CommitID: rootCommit,
					ObjectID: top.id,
					Reason:   "cycle detected in commit ancestry",
				}
			}
			if _, err := b.bitInTarget(rootCommit, top.id); err != nil {
				return nil, err
			}
			obj, err := b.auth.Object(ctx, top.id)
			if err != nil {
				if errors.Is(err, object.ErrNotFound) {
					return nil, &WritingRefusedError{
						Target:   b.location,
						CommitID: rootCommit,
						ObjectID: top.id,
						Reason:   "reachable commit is missing from object source",
						Cause:    err,
					}
				}
				return nil, object.AttachSourceErrorID(top.id, err)
			}
			if obj.Kind() != object.KindCommit {
				return nil, &object.UnexpectedObjectTypeError{
					ID:       top.id,
					Expected: object.KindCommit,
					Actual:   obj.Kind(),
				}
			}
			cm := object.BindReader(obj, b.auth).(object.Commit)
			parents, pErr := cm.Parents(ctx)
			if pErr != nil {
				return nil, object.AttachSourceErrorID(top.id, pErr)
			}
			top.commit = cm
			top.parents = parents
			top.expanded = true
			inStack[top.id] = true

			for _, p := range parents {
				pid := p.ID()
				if _, done := b.commitClosures[pid]; done {
					continue
				}
				if inStack[pid] {
					return nil, &WritingRefusedError{
						Target:   b.location,
						CommitID: rootCommit,
						ObjectID: pid,
						Reason:   "cycle detected in commit ancestry",
					}
				}
				stack = append(stack, frame{id: pid})
			}
			continue
		}

		ws := NewWordSet(int(b.totalObjects))
		cBit, err := b.bitInTarget(rootCommit, top.id)
		if err != nil {
			return nil, err
		}
		ws.Set(cBit)

		for _, p := range top.parents {
			pWS := b.commitClosures[p.ID()]
			ws.Or(pWS)
		}

		rootTree, tErr := top.commit.Tree(ctx)
		if tErr != nil {
			if errors.Is(tErr, object.ErrNotFound) {
				return nil, &WritingRefusedError{
					Target:   b.location,
					CommitID: rootCommit,
					ObjectID: top.id,
					Reason:   "commit root tree is missing from object source",
					Cause:    tErr,
				}
			}
			return nil, object.AttachSourceErrorID(top.id, tErr)
		}
		tWS, tCloseErr := b.treeClosure(ctx, rootCommit, rootTree.ID(), "", make(map[object.ID]bool))
		if tCloseErr != nil {
			return nil, tCloseErr
		}
		ws.Or(tWS)

		b.commitClosures[top.id] = ws
		delete(inStack, top.id)
		stack = stack[:len(stack)-1]
	}

	return b.commitClosures[commitID], nil
}

func (b *targetClosureBuilder) treeClosure(
	ctx context.Context,
	rootCommit object.ID,
	treeID object.ID,
	treePath string,
	activeTrees map[object.ID]bool,
) (*WordSet, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.recordPath(treeID, treePath)
	if cached, ok := b.treeClosures[treeID]; ok {
		return cached, nil
	}
	if activeTrees[treeID] {
		return nil, &WritingRefusedError{
			Target:   b.location,
			CommitID: rootCommit,
			ObjectID: treeID,
			Reason:   "cycle detected in tree hierarchy",
		}
	}
	tBit, err := b.bitInTarget(rootCommit, treeID)
	if err != nil {
		return nil, err
	}

	obj, oErr := b.auth.Object(ctx, treeID)
	if oErr != nil {
		if errors.Is(oErr, object.ErrNotFound) {
			return nil, &WritingRefusedError{
				Target:   b.location,
				CommitID: rootCommit,
				ObjectID: treeID,
				Reason:   "reachable tree is missing from object source",
				Cause:    oErr,
			}
		}
		return nil, object.AttachSourceErrorID(treeID, oErr)
	}
	if obj.Kind() != object.KindTree {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       treeID,
			Expected: object.KindTree,
			Actual:   obj.Kind(),
		}
	}
	entries, eErr := object.BindReader(obj, b.auth).(object.Tree).Entries(ctx)
	if eErr != nil {
		return nil, object.AttachSourceErrorID(treeID, eErr)
	}

	activeTrees[treeID] = true
	ws := NewWordSet(int(b.totalObjects))
	ws.Set(tBit)

	for _, entry := range entries {
		if entry.Mode() == object.ModeGitlink {
			continue
		}
		childID := entry.TargetID()
		childPath := entry.Name()
		if treePath != "" {
			childPath = treePath + "/" + entry.Name()
		}
		if entry.Mode() == object.ModeDir {
			subWS, subErr := b.treeClosure(ctx, rootCommit, childID, childPath, activeTrees)
			if subErr != nil {
				delete(activeTrees, treeID)
				return nil, subErr
			}
			ws.Or(subWS)
			continue
		}

		// Blob entry: verify target presence and kind (reusing Step 1's tipBlobsBM
		// or cached base-layer blob verification to avoid O(commits * entries) lookups).
		bBit, bErr := b.bitInTarget(rootCommit, childID)
		if bErr != nil {
			delete(activeTrees, treeID)
			return nil, bErr
		}
		blobVerified := false
		if bBit >= b.baseObjects && b.tipBlobsBM != nil && b.tipBlobsBM.Get(uint64(bBit)) {
			blobVerified = true
		} else if bBit < b.baseObjects && b.verifiedBlobs != nil && b.verifiedBlobs.Get(bBit) {
			blobVerified = true
		}
		if !blobVerified {
			bObj, bObjErr := b.auth.Object(ctx, childID)
			if bObjErr != nil {
				delete(activeTrees, treeID)
				if errors.Is(bObjErr, object.ErrNotFound) {
					return nil, &WritingRefusedError{
						Target:   b.location,
						CommitID: rootCommit,
						ObjectID: childID,
						Reason:   "reachable blob is missing from object source",
						Cause:    bObjErr,
					}
				}
				return nil, object.AttachSourceErrorID(childID, bObjErr)
			}
			if bObj.Kind() != object.KindBlob {
				delete(activeTrees, treeID)
				return nil, &object.UnexpectedObjectTypeError{
					ID:       childID,
					Expected: object.KindBlob,
					Actual:   bObj.Kind(),
				}
			}
			if bBit < b.baseObjects && b.verifiedBlobs != nil {
				b.verifiedBlobs.Set(bBit)
			}
		}
		b.recordPath(childID, childPath)
		ws.Set(bBit)
	}

	delete(activeTrees, treeID)
	b.treeClosures[treeID] = ws
	return ws, nil
}

func writeLookupTableSection(buf *bytes.Buffer, ordinary []pendingOrdinaryEntry) {
	n := uint32(len(ordinary))
	order := make([]uint32, n)
	for i := range n {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b uint32) int {
		return cmp.Compare(ordinary[a].commitIdxPos, ordinary[b].commitIdxPos)
	})
	inv := make([]uint32, n)
	for rowIdx, entIdx := range order {
		inv[entIdx] = uint32(rowIdx)
	}

	var row [lookupRowBytes]byte
	for _, entIdx := range order {
		ent := ordinary[entIdx]
		xorRow := NoXORBaseRow
		if ent.xorOffset != 0 {
			baseEntIdx := entIdx - uint32(ent.xorOffset)
			xorRow = inv[baseEntIdx]
		}
		binary.BigEndian.PutUint32(row[0:4], ent.commitIdxPos)
		binary.BigEndian.PutUint64(row[4:12], ent.fileOffset)
		binary.BigEndian.PutUint32(row[12:16], xorRow)
		buf.Write(row[:])
	}
}

func writePseudoMergeSection(buf *bytes.Buffer, pms []builtPseudoMerge, loc string) error {
	secStart := uint64(buf.Len())
	pairOffsets := make([]uint64, len(pms))
	pairsByBit := make(map[uint32][]uint32)

	for i, pm := range pms {
		pairOffsets[i] = uint64(buf.Len())
		buf.Write(pm.commitsBM.Encode())
		buf.Write(pm.objectsBM.Encode())
		for _, bit := range pm.memberBits {
			pairsByBit[bit] = append(pairsByBit[bit], uint32(i))
		}
	}

	if uint64(len(pairsByBit)) > math.MaxUint32 {
		return &WritingRefusedError{
			Target: loc,
			Field:  "PseudoMergeCommits",
			Value:  uint64(len(pairsByBit)),
			Max:    math.MaxUint32,
			Reason: "distinct pseudo-merge commit count exceeds uint32",
		}
	}

	sortedBits := make([]uint32, 0, len(pairsByBit))
	for bit := range pairsByBit {
		sortedBits = append(sortedBits, bit)
	}
	slices.Sort(sortedBits)

	lookupStart := uint64(buf.Len())
	nextExt := lookupStart + uint64(len(sortedBits))*pseudoLookupRowBytes

	var rowBuf [pseudoLookupRowBytes]byte
	for _, bit := range sortedBits {
		pList := pairsByBit[bit]
		binary.BigEndian.PutUint32(rowBuf[0:4], bit)
		if len(pList) == 1 {
			binary.BigEndian.PutUint64(rowBuf[4:12], pairOffsets[pList[0]])
		} else {
			if (nextExt & pseudoExtFlag) != 0 {
				return &WritingRefusedError{
					Target: loc,
					Field:  "PseudoMergeExtendedOffset",
					Value:  nextExt,
					Max:    pseudoExtFlag - 1,
					Reason: "pseudo-merge extended offset overflows 63-bit address space",
				}
			}
			binary.BigEndian.PutUint64(rowBuf[4:12], nextExt|pseudoExtFlag)
			nextExt += 4 + uint64(len(pList))*8
		}
		buf.Write(rowBuf[:])
	}

	// Extended rows in matching sortedBits order.
	var u32Buf [4]byte
	var u64Buf [8]byte
	for _, bit := range sortedBits {
		pList := pairsByBit[bit]
		if len(pList) <= 1 {
			continue
		}
		binary.BigEndian.PutUint32(u32Buf[:], uint32(len(pList)))
		buf.Write(u32Buf[:])
		for _, pIdx := range pList {
			binary.BigEndian.PutUint64(u64Buf[:], pairOffsets[pIdx])
			buf.Write(u64Buf[:])
		}
	}

	// P 8-byte pair offsets + 24-byte footer.
	for _, pOff := range pairOffsets {
		binary.BigEndian.PutUint64(u64Buf[:], pOff)
		buf.Write(u64Buf[:])
	}

	var footer [pseudoFooterBytes]byte
	binary.BigEndian.PutUint32(footer[0:4], uint32(len(pms)))
	binary.BigEndian.PutUint32(footer[4:8], uint32(len(sortedBits)))
	binary.BigEndian.PutUint64(footer[8:16], lookupStart-secStart)
	totalSecSize := uint64(buf.Len()) - secStart + pseudoFooterBytes
	binary.BigEndian.PutUint64(footer[16:24], totalSecSize)
	buf.Write(footer[:])
	return nil
}
