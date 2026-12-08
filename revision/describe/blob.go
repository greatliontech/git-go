package describe

import (
	"context"
	"errors"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
)

// ReferenceView composes single-reference lookup (for resolving "HEAD") and
// prefix scanning (for candidate enumeration) in [BlobFromHEAD].
type ReferenceView interface {
	reference.Reader
	reference.Scanner
}

// BlobResult holds the canonical `<commit-identifier>:<path>` string, the
// introducing path and commit description, and shallow/promisor diagnostics
// produced by [Blob] or [BlobFromHEAD].
type BlobResult struct {
	Identifier        string
	BlobID            object.ID
	Path              string
	IntroducingCommit Result
	Shallow           bool
	PromisedCuts      []revision.PromisedCut
}

func validateBlobOptions(opts Options) error {
	if opts.StatusProbe != nil || opts.CheckBroken {
		return &InvalidOptionsError{
			Option: "StatusProbe",
			Reason: "worktree dirty or broken inspection cannot be combined with blob description",
		}
	}
	return ValidateOptions(opts)
}

func validateBlobOperand(b object.Blob, expectedFmt *object.Format) error {
	if b == nil {
		return &InvalidOptionsError{
			Option: "Blob",
			Reason: "nil object.Blob",
			Cause:  &object.InvalidLookupArgumentError{},
		}
	}
	bFmt := b.Format()
	id := b.ID()
	if !bFmt.Valid() {
		return &InvalidOptionsError{
			Option: "Blob",
			Value:  bFmt.String(),
			Reason: "invalid blob hash format",
			Cause:  &object.InvalidIDError{Format: bFmt},
		}
	}
	if id.IsSet() && id.Format() != bFmt {
		return &InvalidOptionsError{
			Option: "Blob",
			Value:  id.String(),
			Reason: "blob ID format does not match blob format",
			Cause:  &object.FormatMismatchError{Expected: bFmt, Actual: id.Format(), ID: id},
		}
	}
	if expectedFmt != nil {
		if !expectedFmt.Valid() {
			*expectedFmt = bFmt
		} else if bFmt != *expectedFmt {
			return &InvalidOptionsError{
				Option: "Blob",
				Value:  id.String(),
				Reason: "blob format does not match store format",
				Cause:  &object.FormatMismatchError{Expected: *expectedFmt, Actual: bFmt, ID: id},
			}
		}
	}
	if !id.IsSet() || id.IsNull() {
		return &InvalidOptionsError{
			Option: "Blob",
			Value:  id.String(),
			Reason: "unset or null blob ID",
			Cause:  &object.InvalidLookupArgumentError{ID: id},
		}
	}
	if k := b.Kind(); k != object.KindBlob {
		return &InvalidOptionsError{
			Option: "Blob",
			Value:  k.String(),
			Reason: "supplied object is not a blob",
			Cause:  &object.UnexpectedObjectTypeError{ID: id, Expected: object.KindBlob, Actual: k},
		}
	}
	return nil
}

func joinPath(base, name string) string {
	if base == "" {
		return name
	}
	return base + "/" + name
}

func mergePromisedCuts(a, b []revision.PromisedCut) []revision.PromisedCut {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	byID := make(map[object.ID]revision.PromisedCut, len(a)+len(b))
	for _, cut := range a {
		cur := byID[cut.ID]
		cur.ID = cut.ID
		cur.Started = cur.Started || cut.Started
		cur.Excluded = cur.Excluded || cut.Excluded
		byID[cut.ID] = cur
	}
	for _, cut := range b {
		cur := byID[cut.ID]
		cur.ID = cut.ID
		cur.Started = cur.Started || cut.Started
		cur.Excluded = cur.Excluded || cut.Excluded
		byID[cut.ID] = cur
	}
	ids := make([]object.ID, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	out := make([]revision.PromisedCut, len(ids))
	for i, id := range slices.Clone(ids) {
		out[i] = byID[id]
	}
	return out
}

// Blob walks start's history in reversed default commit order, visits
// each commit's trees in commit order, describes the first commit whose tree
// contains blob using opts, and formats `<commit-identifier>:<path>`.
func Blob(
	ctx context.Context,
	objs object.Reader,
	refs reference.Scanner,
	start object.Commit,
	blob object.Blob,
	opts Options,
) (BlobResult, error) {
	assertContext(ctx)

	expectedFmt, storeErr := validateReaderAndScanner(objs, refs)
	startErr := validateCommitOperand("Start", start, &expectedFmt)
	blobErr := validateBlobOperand(blob, &expectedFmt)
	optErr := validateBlobOptions(opts)
	if optErr != nil {
		return BlobResult{}, optErr
	}
	if storeErr != nil {
		return BlobResult{}, storeErr
	}
	if startErr != nil {
		return BlobResult{}, startErr
	}
	if blobErr != nil {
		return BlobResult{}, blobErr
	}

	if err := ctx.Err(); err != nil {
		return BlobResult{}, err
	}

	readCtx := promisor.WithoutFetch(ctx)
	gt := revision.NewGraphTracker()
	boundStart, err := bindAndVerifyCommit(readCtx, objs, start, gt)
	if err != nil {
		return BlobResult{}, err
	}

	targetBlobID := blob.ID()
	entries, walkRep, err := revision.Collect(readCtx, revision.WalkDefinition{
		Starts: []object.Commit{boundStart},
		Options: revision.WalkOptions{
			Order:   revision.OrderDefault,
			Reverse: true,
		},
	})
	if err != nil {
		return BlobResult{}, err
	}

	seenTrees := make(map[object.ID]struct{}, len(entries)*2)
	seenBlobs := make(map[object.ID]struct{}, len(entries)*2)

	var (
		foundCommit object.Commit
		foundPath   string
	)

	var searchTree func(treeID object.ID, basePath string) (bool, error)
	searchTree = func(treeID object.ID, basePath string) (bool, error) {
		if err := readCtx.Err(); err != nil {
			return false, err
		}
		if _, seen := seenTrees[treeID]; seen {
			return false, nil
		}
		seenTrees[treeID] = struct{}{}

		tObj, tErr := objs.Object(readCtx, treeID)
		if tErr != nil {
			return false, object.AttachSourceErrorID(treeID, tErr)
		}
		if tObj.Kind() != object.KindTree {
			return false, &object.UnexpectedObjectTypeError{
				ID:       treeID,
				Expected: object.KindTree,
				Actual:   tObj.Kind(),
			}
		}
		tr, ok := tObj.(object.Tree)
		if !ok {
			upgraded, uErr := object.NewLazyObject(treeID, object.KindTree, tObj, objs)
			if uErr != nil {
				return false, uErr
			}
			tr = upgraded.(object.Tree)
		}
		treeEntries, eErr := tr.Entries(readCtx)
		if eErr != nil {
			return false, object.AttachSourceErrorID(treeID, eErr)
		}

		for _, te := range treeEntries {
			if err := readCtx.Err(); err != nil {
				return false, err
			}
			mode := te.Mode()
			if mode == object.ModeGitlink {
				continue
			}
			childPath := joinPath(basePath, te.Name())
			entryID := te.TargetID()
			if mode == object.ModeDir {
				found, dErr := searchTree(entryID, childPath)
				if dErr != nil || found {
					return found, dErr
				}
				continue
			}
			if _, seen := seenBlobs[entryID]; seen {
				continue
			}
			seenBlobs[entryID] = struct{}{}
			if entryID == targetBlobID {
				bObj, bErr := objs.Object(readCtx, entryID)
				if bErr != nil {
					if !(errors.Is(bErr, promisor.ErrPromised) || (errors.Is(bErr, object.ErrNotFound) && object.HasInMemoryPayload(blob))) {
						return false, object.AttachSourceErrorID(entryID, bErr)
					}
				} else if bObj.Kind() != object.KindBlob {
					return false, &object.UnexpectedObjectTypeError{
						ID:       entryID,
						Expected: object.KindBlob,
						Actual:   bObj.Kind(),
					}
				}
				foundPath = childPath
				return true, nil
			}
		}
		return false, nil
	}

	for _, entry := range entries {
		if err := readCtx.Err(); err != nil {
			return BlobResult{}, err
		}
		rootTree, tErr := entry.Commit.Tree(readCtx)
		if tErr != nil {
			return BlobResult{}, object.AttachSourceErrorID(entry.Commit.ID(), tErr)
		}
		if rootTree == nil || !rootTree.ID().IsSet() || rootTree.ID().IsNull() {
			return BlobResult{}, &object.CapabilityUnavailableError{
				Capability:         "Commit.Tree",
				Subject:            entry.Commit.ID().String(),
				RequestedSemantics: "blob description requires commit root tree links",
			}
		}
		found, sErr := searchTree(rootTree.ID(), "")
		if sErr != nil {
			return BlobResult{}, sErr
		}
		if found {
			foundCommit = entry.Commit
			break
		}
	}

	if foundCommit == nil {
		return BlobResult{}, &CannotDescribeError{
			Subject: targetBlobID,
			Reason:  ReasonBlobNotReachable,
		}
	}

	commitRes, err := Describe(ctx, objs, refs, foundCommit, opts)
	if err != nil {
		return BlobResult{}, err
	}

	return BlobResult{
		Identifier:        commitRes.Identifier + ":" + foundPath,
		BlobID:            targetBlobID,
		Path:              foundPath,
		IntroducingCommit: commitRes,
		Shallow:           walkRep.Shallow || commitRes.Shallow,
		PromisedCuts:      mergePromisedCuts(walkRep.PromisedCuts, commitRes.PromisedCuts),
	}, nil
}

// BlobFromHEAD resolves "HEAD" in refs to its starting commit (failing
// with [ReasonUnbornHEAD] when "HEAD" is absent or unborn) and delegates to
// [Blob].
func BlobFromHEAD(
	ctx context.Context,
	objs object.Reader,
	refs ReferenceView,
	blob object.Blob,
	opts Options,
) (BlobResult, error) {
	assertContext(ctx)

	var refScanner reference.Scanner
	if refs != nil {
		refScanner = refs
	}
	expectedFmt, storeErr := validateReaderAndScanner(objs, refScanner)
	blobErr := validateBlobOperand(blob, &expectedFmt)
	optErr := validateBlobOptions(opts)
	if optErr != nil {
		return BlobResult{}, optErr
	}
	if storeErr != nil {
		return BlobResult{}, storeErr
	}
	if blobErr != nil {
		return BlobResult{}, blobErr
	}

	if err := ctx.Err(); err != nil {
		return BlobResult{}, err
	}

	readCtx := promisor.WithoutFetch(ctx)
	res, err := reference.Resolve(readCtx, refs, reference.MustNewName("HEAD"))
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return BlobResult{}, &CannotDescribeError{
				Subject: blob.ID(),
				Reason:  ReasonUnbornHEAD,
			}
		}
		return BlobResult{}, err
	}
	if res.Unborn || !res.ID.IsSet() || res.ID.IsNull() {
		return BlobResult{}, &CannotDescribeError{
			Subject: blob.ID(),
			Reason:  ReasonUnbornHEAD,
		}
	}
	if expectedFmt.Valid() && res.ID.Format() != expectedFmt {
		return BlobResult{}, &object.FormatMismatchError{
			Expected: expectedFmt,
			Actual:   res.ID.Format(),
			ID:       res.ID,
		}
	}

	headObj, err := objs.Object(readCtx, res.ID)
	if err != nil {
		return BlobResult{}, object.AttachSourceErrorID(res.ID, err)
	}
	startCommit, err := revision.PeelToCommit(readCtx, object.BindReader(headObj, objs))
	if err != nil {
		return BlobResult{}, err
	}
	return Blob(ctx, objs, refs, startCommit, blob, opts)
}
