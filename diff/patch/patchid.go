package patch

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
)

const (
	panicNilContextPatchID       = "patch: nil context.Context in ComputePatchID is misuse"
	panicNilContextPatchHeaderID = "patch: nil context.Context in ComputePatchHeaderID is misuse"
	panicNilContextCommitPatchID = "patch: nil context.Context in ComputeCommitPatchID is misuse"
	panicNilContextCommitHdrID   = "patch: nil context.Context in ComputeCommitPatchHeaderID is misuse"
)

// ComputePatchID computes the order-independent stable patch ID over diffs in
// format using source for blob sizes and content bytes (defaulting to
// [diff.EntryContentSource] when source is nil).
//
// An empty difference (zero changed files or an all-zero modular digest sum)
// returns format.NullID with a nil error.
func ComputePatchID(
	ctx context.Context,
	format object.Format,
	diffs []diff.TreeDifference,
	source diff.ContentSource,
) (object.ID, error) {
	if ctx == nil {
		panic(panicNilContextPatchID)
	}
	if source == nil {
		source = diff.EntryContentSource()
	}
	return computePatchIDInternal(ctx, format, diffs, source, false)
}

// ComputePatchHeaderID computes the header-only patch-ID prehash over diffs in
// format without reading blob sizes or contents, suitable as a fast first-phase
// prefilter before full content patch-ID comparison.
func ComputePatchHeaderID(
	ctx context.Context,
	format object.Format,
	diffs []diff.TreeDifference,
) (object.ID, error) {
	if ctx == nil {
		panic(panicNilContextPatchHeaderID)
	}
	return computePatchIDInternal(ctx, format, diffs, nil, true)
}

// ComputeCommitPatchID compares commit's tree against its sole parent's tree
// (or an empty tree for a root commit) using recursive files-only traversal
// restricted by selector (without rename detection, textconv, or external diff)
// and computes the commit's stable patch ID.
//
// For merge commits (two or more parents), ComputeCommitPatchID returns
// (object.ID{}, false, nil). For root and single-parent commits, defined is
// true and an empty difference returns (format.NullID, true, nil).
func ComputeCommitPatchID(
	ctx context.Context,
	commit object.Commit,
	selector diff.Selector,
) (object.ID, bool, error) {
	if ctx == nil {
		panic(panicNilContextCommitPatchID)
	}
	return computeCommitPatchIDInternal(ctx, commit, selector, false)
}

// ComputeCommitPatchHeaderID computes the header-only patch-ID prehash for a
// root or single-parent commit without reading blob contents, returning
// (object.ID{}, false, nil) for merge commits.
func ComputeCommitPatchHeaderID(
	ctx context.Context,
	commit object.Commit,
	selector diff.Selector,
) (object.ID, bool, error) {
	if ctx == nil {
		panic(panicNilContextCommitHdrID)
	}
	return computeCommitPatchIDInternal(ctx, commit, selector, true)
}

func computeCommitPatchIDInternal(
	ctx context.Context,
	commit object.Commit,
	selector diff.Selector,
	headerOnly bool,
) (object.ID, bool, error) {
	if err := validateCommitPatchIDInput(commit); err != nil {
		return object.ID{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return object.ID{}, false, err
	}

	commitID := commit.ID()
	format := commit.Format()

	parents, err := commit.Parents(ctx)
	if err != nil {
		return object.ID{}, false, object.AttachSourceErrorID(commitID, err)
	}
	for _, p := range parents {
		if p == nil {
			return object.ID{}, false, &object.CorruptError{
				ID:     commitID,
				Detail: "commit reported nil parent capability",
			}
		}
		pFmt := p.Format()
		if !pFmt.Valid() {
			return object.ID{}, false, &object.InvalidIDError{Format: pFmt}
		}
		if pFmt != format {
			return object.ID{}, false, &object.FormatMismatchError{
				Expected: format,
				Actual:   pFmt,
				ID:       p.ID(),
			}
		}
		if pID := p.ID(); pID.Format().Valid() && pID.Format() != format {
			return object.ID{}, false, &object.FormatMismatchError{
				Expected: format,
				Actual:   pID.Format(),
				ID:       pID,
			}
		}
	}
	if len(parents) >= 2 {
		return object.ID{}, false, nil
	}

	var parentTree object.Tree
	if len(parents) == 1 {
		parent := parents[0]
		pt, ptErr := parent.Tree(ctx)
		if ptErr != nil {
			return object.ID{}, false, object.AttachSourceErrorID(parent.ID(), ptErr)
		}
		if pt == nil {
			return object.ID{}, false, &object.CorruptError{
				ID:     parent.ID(),
				Detail: "parent commit reported nil tree capability",
			}
		}
		if !pt.Format().Valid() {
			return object.ID{}, false, &object.InvalidIDError{Format: pt.Format()}
		}
		if pt.Format() != format {
			return object.ID{}, false, &object.FormatMismatchError{
				Expected: format,
				Actual:   pt.Format(),
				ID:       pt.ID(),
			}
		}
		parentTree = pt
	}

	commitTree, err := commit.Tree(ctx)
	if err != nil {
		return object.ID{}, false, object.AttachSourceErrorID(commitID, err)
	}
	if commitTree == nil {
		return object.ID{}, false, &object.CorruptError{
			ID:     commitID,
			Detail: "commit reported nil tree capability",
		}
	}
	if !commitTree.Format().Valid() {
		return object.ID{}, false, &object.InvalidIDError{Format: commitTree.Format()}
	}
	if commitTree.Format() != format {
		return object.ID{}, false, &object.FormatMismatchError{
			Expected: format,
			Actual:   commitTree.Format(),
			ID:       commitTree.ID(),
		}
	}

	walkOpts := diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: selector,
	}
	var diffs []diff.TreeDifference
	for d, wErr := range diff.WalkTrees(ctx, parentTree, commitTree, walkOpts) {
		if wErr != nil {
			return object.ID{}, false, wErr
		}
		diffs = append(diffs, d)
	}

	if headerOnly {
		id, hErr := computePatchIDInternal(ctx, format, diffs, nil, true)
		if hErr != nil {
			return object.ID{}, false, hErr
		}
		return id, true, nil
	}
	id, pErr := computePatchIDInternal(ctx, format, diffs, diff.EntryContentSource(), false)
	if pErr != nil {
		return object.ID{}, false, pErr
	}
	return id, true, nil
}

func validateCommitPatchIDInput(commit object.Commit) error {
	if commit == nil {
		return &InvalidPatchOptionsError{
			Option: "Commit",
			Role:   "patch_id",
			Reason: "commit must not be nil",
		}
	}
	format := commit.Format()
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	id := commit.ID()
	if id.IsSet() && id.Format() != format {
		return &object.FormatMismatchError{
			Expected: format,
			Actual:   id.Format(),
			ID:       id,
		}
	}
	if !id.IsSet() || id.IsNull() {
		return &object.InvalidLookupArgumentError{ID: id}
	}
	if commit.Kind() != object.KindCommit {
		return &object.UnexpectedObjectTypeError{
			ID:       id,
			Expected: object.KindCommit,
			Actual:   commit.Kind(),
		}
	}
	return nil
}

func validatePatchIDDiffs(format object.Format, diffs []diff.TreeDifference) error {
	if !format.Valid() {
		return &InvalidPatchOptionsError{
			Option: "Format",
			Role:   "patch_id",
			Value:  format.String(),
			Reason: "hash format must be sha1 or sha256",
		}
	}

	checkSideFmt := func(side diff.Side) error {
		if !side.Present {
			return nil
		}
		if side.ID.Format().Valid() && side.ID.Format() != format {
			return &object.FormatMismatchError{
				Expected: format,
				Actual:   side.ID.Format(),
				ID:       side.ID,
			}
		}
		if side.Entry != nil {
			if side.Entry.Format().Valid() && side.Entry.Format() != format {
				return &object.FormatMismatchError{
					Expected: format,
					Actual:   side.Entry.Format(),
					ID:       side.Entry.TargetID(),
				}
			}
			if side.Entry.TargetID().Format().Valid() && side.Entry.TargetID().Format() != format {
				return &object.FormatMismatchError{
					Expected: format,
					Actual:   side.Entry.TargetID().Format(),
					ID:       side.Entry.TargetID(),
				}
			}
			if obj, ok := side.Entry.Object(); ok && obj != nil {
				if obj.Format().Valid() && obj.Format() != format {
					return &object.FormatMismatchError{
						Expected: format,
						Actual:   obj.Format(),
						ID:       obj.ID(),
					}
				}
				if obj.ID().Format().Valid() && obj.ID().Format() != format {
					return &object.FormatMismatchError{
						Expected: format,
						Actual:   obj.ID().Format(),
						ID:       obj.ID(),
					}
				}
			}
		}
		return nil
	}

	for i, d := range diffs {
		if (d.Old.Present && d.Old.Mode == object.ModeDir) || (d.New.Present && d.New.Mode == object.ModeDir) {
			return &InvalidPatchOptionsError{
				Option: fmt.Sprintf("Diffs[%d]", i),
				Role:   "nondirectory",
				Value:  diff.EffectivePath(d),
				Reason: "directory difference rows are not permitted",
			}
		}
		if err := checkSideFmt(d.Old); err != nil {
			return err
		}
		if err := checkSideFmt(d.New); err != nil {
			return err
		}
		if (!d.Old.Present && !d.New.Present) || d.Status == diff.StatusUnknown || d.Status == diff.StatusUnmerged {
			continue
		}
		if d.Old.Present {
			if _, ok := diff.InterpretedMode(d.Old.Mode); !ok {
				return &InvalidPatchOptionsError{
					Option: fmt.Sprintf("Diffs[%d].Old.Mode", i),
					Role:   "mode",
					Value:  fmt.Sprintf("%06o", uint32(d.Old.Mode)),
					Reason: "invalid or unsupported tree entry mode",
				}
			}
		}
		if d.New.Present {
			if _, ok := diff.InterpretedMode(d.New.Mode); !ok {
				return &InvalidPatchOptionsError{
					Option: fmt.Sprintf("Diffs[%d].New.Mode", i),
					Role:   "mode",
					Value:  fmt.Sprintf("%06o", uint32(d.New.Mode)),
					Reason: "invalid or unsupported tree entry mode",
				}
			}
		}
	}
	return nil
}

func resolvePatchSideID(side diff.Side) object.ID {
	if side.ID.IsSet() && !side.ID.IsNull() {
		return side.ID
	}
	if side.Entry != nil {
		if tid := side.Entry.TargetID(); tid.IsSet() && !tid.IsNull() {
			return tid
		}
		if obj, ok := side.Entry.Object(); ok && obj != nil {
			if oid := obj.ID(); oid.IsSet() && !oid.IsNull() {
				return oid
			}
		}
	}
	return side.ID
}

// stripGitSpace removes Git's 4-byte whitespace set (' ', '\t', '\r', '\n')
// while preserving '\v' (VT), '\f' (FF), and all other bytes.
func stripGitSpace(s string) string {
	hasSpace := false
	for i := 0; i < len(s); i++ {
		if lines.IsGitSpace(s[i]) {
			hasSpace = true
			break
		}
	}
	if !hasSpace {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if !lines.IsGitSpace(s[i]) {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

type patchIDSideContent struct {
	data     []byte
	isBinary bool
}

func loadPatchIDSide(
	ctx context.Context,
	side diff.Side,
	mode object.Mode,
	sideID object.ID,
	source diff.ContentSource,
	classifier diff.BinaryClassifier,
) (patchIDSideContent, error) {
	if !side.Present {
		return patchIDSideContent{}, nil
	}
	if mode == object.ModeGitlink {
		if !sideID.IsSet() || sideID.IsNull() {
			return patchIDSideContent{}, &object.InvalidLookupArgumentError{ID: side.ID}
		}
		return patchIDSideContent{
			data:     FormatSubmoduleShort(sideID, false),
			isBinary: false,
		}, nil
	}

	sz, err := source.Size(ctx, side)
	if err != nil {
		return patchIDSideContent{}, err
	}
	if sz > uint64(diff.DefaultBinarySizeThreshold) {
		return patchIDSideContent{isBinary: true}, nil
	}

	data, err := source.Read(ctx, side)
	if err != nil {
		return patchIDSideContent{}, err
	}
	isBin, err := classifier.IsBinary(ctx, uint64(len(data)), data)
	if err != nil {
		return patchIDSideContent{}, err
	}
	if isBin {
		return patchIDSideContent{isBinary: true}, nil
	}
	return patchIDSideContent{
		data:     data,
		isBinary: false,
	}, nil
}

func hexForPatchIDSide(present bool, sideID object.ID, rawSideID object.ID, nullHex string) (string, error) {
	if !present {
		return nullHex, nil
	}
	if !sideID.IsSet() || sideID.IsNull() {
		return "", &object.InvalidLookupArgumentError{ID: rawSideID}
	}
	return sideID.String(), nil
}

func computePatchIDInternal(
	ctx context.Context,
	format object.Format,
	diffs []diff.TreeDifference,
	source diff.ContentSource,
	headerOnly bool,
) (object.ID, error) {
	if err := validatePatchIDDiffs(format, diffs); err != nil {
		return object.ID{}, err
	}
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}

	nullID, err := format.NullID()
	if err != nil {
		return object.ID{}, err
	}
	nullHex := nullID.String()
	rawSize := format.RawSize()
	var total [object.SHA256RawSize]byte

	classifier := diff.GitBinaryClassifier(diff.DefaultBinarySizeThreshold)
	myersOpts := lines.Options{
		Algorithm:         lines.Myers(),
		Whitespace:        lines.WhitespaceNone,
		IndentHeuristic:   false,
		ContextLines:      lines.DefaultContextLines,
		MaxComparisonSize: lines.DefaultMaxComparisonSize,
	}

	writeStr := func(h *object.RawHasher, s string) {
		if len(s) > 0 {
			_, _ = h.Write([]byte(s))
		}
	}

	for _, d := range diffs {
		if err := ctx.Err(); err != nil {
			return object.ID{}, err
		}
		if (!d.Old.Present && !d.New.Present) || d.Status == diff.StatusUnknown || d.Status == diff.StatusUnmerged {
			continue
		}

		var oldMode, newMode object.Mode
		if d.Old.Present {
			oldMode, _ = diff.InterpretedMode(d.Old.Mode)
		}
		if d.New.Present {
			newMode, _ = diff.InterpretedMode(d.New.Mode)
		}

		oldPath := d.Old.Path
		newPath := d.New.Path
		if d.Old.Present && oldPath == "" {
			oldPath = diff.EffectivePath(d)
		}
		if d.New.Present && newPath == "" {
			newPath = diff.EffectivePath(d)
		}
		if !d.Old.Present {
			oldPath = newPath
		} else if !d.New.Present {
			newPath = oldPath
		}

		oldID := resolvePatchSideID(d.Old)
		newID := resolvePatchSideID(d.New)

		// Skip unmodified pairs.
		if d.Old.Present && d.New.Present &&
			oldMode == newMode &&
			oldPath == newPath &&
			oldID.IsSet() && !oldID.IsNull() &&
			oldID == newID {
			continue
		}

		hasher, err := object.NewRawHasher(format)
		if err != nil {
			return object.ID{}, err
		}

		wsOld := stripGitSpace(oldPath)
		wsNew := stripGitSpace(newPath)

		writeStr(hasher, "diff--git")
		writeStr(hasher, "a/")
		writeStr(hasher, wsOld)
		writeStr(hasher, "b/")
		writeStr(hasher, wsNew)

		if !d.Old.Present {
			writeStr(hasher, fmt.Sprintf("newfilemode%06o", uint32(newMode)))
		} else if !d.New.Present {
			writeStr(hasher, fmt.Sprintf("deletedfilemode%06o", uint32(oldMode)))
		} else if oldMode != newMode {
			writeStr(hasher, fmt.Sprintf("oldmode%06o", uint32(oldMode)))
			writeStr(hasher, fmt.Sprintf("newmode%06o", uint32(newMode)))
		}

		if !headerOnly {
			oldLoaded, err := loadPatchIDSide(diff.WithSideDirection(ctx, false), d.Old, oldMode, oldID, source, classifier)
			if err != nil {
				return object.ID{}, err
			}

			var newLoaded patchIDSideContent
			if !oldLoaded.isBinary {
				if d.Old.Present && d.New.Present &&
					oldMode != object.ModeGitlink && newMode != object.ModeGitlink &&
					oldID.IsSet() && !oldID.IsNull() && oldID == newID {
					newLoaded = oldLoaded
				} else {
					newLoaded, err = loadPatchIDSide(diff.WithSideDirection(ctx, true), d.New, newMode, newID, source, classifier)
					if err != nil {
						return object.ID{}, err
					}
				}
			}

			if oldLoaded.isBinary || newLoaded.isBinary {
				oldHex, err := hexForPatchIDSide(d.Old.Present, oldID, d.Old.ID, nullHex)
				if err != nil {
					return object.ID{}, err
				}
				newHex, err := hexForPatchIDSide(d.New.Present, newID, d.New.ID, nullHex)
				if err != nil {
					return object.ID{}, err
				}
				writeStr(hasher, oldHex)
				writeStr(hasher, newHex)
			} else {
				if !d.Old.Present {
					writeStr(hasher, "---/dev/null")
					writeStr(hasher, "+++b/")
					writeStr(hasher, wsNew)
				} else if !d.New.Present {
					writeStr(hasher, "---a/")
					writeStr(hasher, wsOld)
					writeStr(hasher, "+++/dev/null")
				} else {
					writeStr(hasher, "---a/")
					writeStr(hasher, wsOld)
					writeStr(hasher, "+++b/")
					writeStr(hasher, wsNew)
				}

				if !bytes.Equal(oldLoaded.data, newLoaded.data) {
					lineDiff, err := lines.CompareBytes(ctx, oldLoaded.data, newLoaded.data, myersOpts)
					if err != nil {
						return object.ID{}, err
					}
					for _, hunk := range lineDiff.Hunks {
						for _, hl := range hunk.Lines {
							switch hl.Kind {
							case lines.HunkLineRemoved:
								writeStr(hasher, "-")
							case lines.HunkLineAdded:
								writeStr(hasher, "+")
							case lines.HunkLineContext:
								// Leading ' ' is in the 4-byte ASCII whitespace set and omitted before hashing.
							}
							writeStr(hasher, stripGitSpace(hl.Line.Raw))
						}
					}
				}
			}
		}

		fileID, err := hasher.SumID()
		if err != nil {
			return object.ID{}, err
		}
		accumulatePatchDigest(total[:rawSize], fileID.RawBytes())
	}

	return object.IDFromRawBytes(format, total[:rawSize])
}

func accumulatePatchDigest(total, fileRaw []byte) {
	var carry uint16
	for i := range total {
		carry += uint16(total[i]) + uint16(fileRaw[i])
		total[i] = byte(carry)
		carry >>= 8
	}
}
