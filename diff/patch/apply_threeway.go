package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
)

// ThreeWayPolicy selects whether three-way merge is disabled, attempted first
// (`git apply --3way`), or attempted only after direct hunk application fails
// (`git am --3way`).
type ThreeWayPolicy uint8

const (
	// ThreeWayNone (the zero value) disables three-way merge.
	ThreeWayNone ThreeWayPolicy = 0
	// ThreeWayFirst (`git apply --3way`) attempts three-way merge first (and
	// marks occupied creation/rename/copy targets direct-to-three-way), falling
	// back to direct hunk application when three-way is skipped or fails unless
	// marked direct-to-three-way.
	ThreeWayFirst ThreeWayPolicy = 1
	// ThreeWayFallbackAfterFailure (`git am --3way`) attempts direct patch
	// application first and runs three-way merge only if direct application fails.
	ThreeWayFallbackAfterFailure ThreeWayPolicy = 2
)

// Valid reports whether p is a defined ThreeWayPolicy.
func (p ThreeWayPolicy) Valid() bool {
	switch p {
	case ThreeWayNone, ThreeWayFirst, ThreeWayFallbackAfterFailure:
		return true
	default:
		return false
	}
}

// String returns the canonical name of p.
func (p ThreeWayPolicy) String() string {
	switch p {
	case ThreeWayNone:
		return "none"
	case ThreeWayFirst:
		return "first"
	case ThreeWayFallbackAfterFailure:
		return "fallback"
	default:
		return fmt.Sprintf("ThreeWayPolicy(%d)", uint8(p))
	}
}

// ThreeWayFavor selects side favoritism during three-way patch merge (`--ours`
// / `--theirs`).
type ThreeWayFavor uint8

const (
	// ThreeWayFavorNone (the zero value) leaves conflicting sides unsettled.
	ThreeWayFavorNone ThreeWayFavor = 0
	// ThreeWayFavorOurs settles conflicts in favor of the current target (`ours`).
	ThreeWayFavorOurs ThreeWayFavor = 1
	// ThreeWayFavorTheirs settles conflicts in favor of the patch (`theirs`).
	ThreeWayFavorTheirs ThreeWayFavor = 2
)

// Valid reports whether f is a defined ThreeWayFavor.
func (f ThreeWayFavor) Valid() bool {
	switch f {
	case ThreeWayFavorNone, ThreeWayFavorOurs, ThreeWayFavorTheirs:
		return true
	default:
		return false
	}
}

// String returns the canonical name of f.
func (f ThreeWayFavor) String() string {
	switch f {
	case ThreeWayFavorNone:
		return "none"
	case ThreeWayFavorOurs:
		return "ours"
	case ThreeWayFavorTheirs:
		return "theirs"
	default:
		return fmt.Sprintf("ThreeWayFavor(%d)", uint8(f))
	}
}

// ThreeWayConflict records one unresolved conflict region across `Base`,
// `Ours`, `Theirs`, and optional presented `Result` line coordinates.
type ThreeWayConflict struct {
	Base   lines.Range
	Ours   lines.Range
	Theirs lines.Range
	Result lines.Range
}

// ThreeWaySettlement records one settled conflict region in a three-way merge.
type ThreeWaySettlement struct {
	Kind   string
	Base   lines.Range
	Ours   lines.Range
	Theirs lines.Range
	Result lines.Range
}

// ThreeWayMergeRequest carries the path, byte contents, and favor/union choice
// passed to a [ThreeWayMerger].
type ThreeWayMergeRequest struct {
	Path   string
	Base   []byte
	Ours   []byte
	Theirs []byte
	Favor  ThreeWayFavor
	Union  bool
}

// ThreeWayMergeResult holds the clean or conflicted outcome of a
// [ThreeWayMerger] without requiring fabricated conflict markers when
// conflicted.
type ThreeWayMergeResult struct {
	Clean          bool
	BinaryConflict bool
	Content        []byte
	Conflicts      []ThreeWayConflict
	Settlements    []ThreeWaySettlement
}

// ThreeWayMerger performs three-way content merge analysis/resolution for
// `(ctx, path, base, ours, theirs)`.
type ThreeWayMerger interface {
	MergePatchThreeWay(ctx context.Context, req ThreeWayMergeRequest) (ThreeWayMergeResult, error)
}

// ThreeWayMergerFunc adapts an ordinary function to [ThreeWayMerger].
type ThreeWayMergerFunc func(ctx context.Context, req ThreeWayMergeRequest) (ThreeWayMergeResult, error)

// MergePatchThreeWay invokes f(ctx, req), or fails with [ErrInvalidApplyOptions]
// when f is nil.
func (f ThreeWayMergerFunc) MergePatchThreeWay(ctx context.Context, req ThreeWayMergeRequest) (ThreeWayMergeResult, error) {
	if ctx == nil {
		panic("patch: nil context.Context in ThreeWayMergerFunc.MergePatchThreeWay is misuse")
	}
	if f == nil {
		return ThreeWayMergeResult{}, &InvalidApplyOptionsError{
			Path:   req.Path,
			Option: "ThreeWay.Merger",
			Reason: "nil ThreeWayMergerFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return ThreeWayMergeResult{}, err
	}
	return f(ctx, req)
}

// ThreeWayPresenter materializes concrete bytes (such as `<<<<<<<` conflict
// markers) from an unresolved [ThreeWayMergeResult] when explicitly opted into.
type ThreeWayPresenter interface {
	PresentThreeWayConflict(ctx context.Context, req ThreeWayMergeRequest, res ThreeWayMergeResult) ([]byte, []ThreeWayConflict, error)
}

// ThreeWayPresenterFunc adapts an ordinary function to [ThreeWayPresenter].
type ThreeWayPresenterFunc func(ctx context.Context, req ThreeWayMergeRequest, res ThreeWayMergeResult) ([]byte, []ThreeWayConflict, error)

// PresentThreeWayConflict invokes f(ctx, req, res), or fails with
// [ErrInvalidApplyOptions] when f is nil.
func (f ThreeWayPresenterFunc) PresentThreeWayConflict(ctx context.Context, req ThreeWayMergeRequest, res ThreeWayMergeResult) ([]byte, []ThreeWayConflict, error) {
	if ctx == nil {
		panic("patch: nil context.Context in ThreeWayPresenterFunc.PresentThreeWayConflict is misuse")
	}
	if f == nil {
		return nil, nil, &InvalidApplyOptionsError{
			Path:   req.Path,
			Option: "ThreeWay.Presenter",
			Reason: "nil ThreeWayPresenterFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return f(ctx, req, res)
}

// ThreeWayOptions configures three-way patch application.
type ThreeWayOptions struct {
	Policy    ThreeWayPolicy
	Favor     ThreeWayFavor
	Union     bool
	Merger    ThreeWayMerger
	Presenter ThreeWayPresenter
}

// DefaultThreeWayOptions returns [ThreeWayOptions] with three-way merge
// disabled ([ThreeWayNone]) and [ThreeWayFavorNone].
func DefaultThreeWayOptions() ThreeWayOptions {
	return ThreeWayOptions{}
}

// ThreeWayStages holds the in-memory Stage 1 (`BaseBlob`), Stage 2
// (`OursBlob`), Stage 3 (`TheirsBlob`), optional `ResultBlob`, and
// conflict/settlement records for a path resolved or conflicted via three-way
// merge.
//
// `BaseBlob` is nil when a direct-to-three-way creation had an absent stage-1
// ancestor slot; otherwise `BaseBlob.ID` identifies the resolved base blob.
type ThreeWayStages struct {
	Used           bool
	DirectToThree  bool
	Clean          bool
	BinaryConflict bool
	BaseBlob       object.Blob
	OursBlob       object.Blob
	TheirsBlob     object.Blob
	ResultBlob     object.Blob
	Conflicts      []ThreeWayConflict
	Settlements    []ThreeWaySettlement
}

func hasAddedOrRemovedLines(fp FilePatch) bool {
	if fp.IsBinary {
		return true
	}
	for _, h := range fp.Hunks {
		for _, hl := range h.Lines {
			if hl.Kind == LineAdded || hl.Kind == LineRemoved {
				return true
			}
		}
	}
	return false
}

func shouldSkipThreeWay(fp FilePatch, directToThreeWay bool) bool {
	if !fp.Diff.New.Present {
		return true
	}
	if fp.Diff.Old.Mode == object.ModeGitlink || fp.Diff.New.Mode == object.ModeGitlink {
		return true
	}
	if !fp.Diff.Old.Present && !directToThreeWay {
		return true
	}
	if fp.Diff.Status == diff.StatusRenamed && !hasAddedOrRemovedLines(fp) {
		return true
	}
	return false
}

type threeWayAttempt struct {
	skipped           bool
	unavailable       bool
	whitespaceRefused bool
	condition         ApplyFailureCondition
	reason            string
	fatalErr          error
	mergeErr          error
	wsFindings        []WhitespaceFinding
	fixedWS           int
	stages            ThreeWayStages
	hasResultContent  bool
	resultContent     []byte
}

func resolveThreeWayBaseBlob(
	ctx context.Context,
	objs object.Reader,
	fp FilePatch,
	format object.Format,
) ([]byte, object.Blob, bool, string, error) {
	if !fp.Diff.Old.Present {
		return []byte{}, nil, true, "", nil
	}
	if objs == nil {
		return nil, nil, false, "three-way merge requires an object.Reader to resolve base blobs", nil
	}

	var baseID object.ID
	if fp.Diff.Old.ID.IsSet() {
		if fp.Diff.Old.ID.Format() != format {
			return nil, nil, false, "", &object.FormatMismatchError{
				Expected: format,
				Actual:   fp.Diff.Old.ID.Format(),
				ID:       fp.Diff.Old.ID,
			}
		}
		if fp.Diff.Old.ID.IsNull() {
			return nil, nil, false, "patch records null old blob ID", nil
		}
		baseID = fp.Diff.Old.ID
	} else {
		if fp.OldAbbrev == "" || isAllZeroHex(fp.OldAbbrev) {
			return nil, nil, false, "patch lacks base blob object ID information for three-way merge", nil
		}
		resolved, err := object.ResolvePrefixKind(ctx, objs, fp.OldAbbrev, object.KindBlob)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, object.ErrAmbiguousPrefix) || errors.Is(err, object.ErrUnexpectedObjectType) {
				return nil, nil, false, fmt.Sprintf("unavailable or ambiguous base blob %q: %v", fp.OldAbbrev, err), nil
			}
			return nil, nil, false, "", err
		}
		baseID = resolved
	}

	obj, err := objs.Object(ctx, baseID)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return nil, nil, false, fmt.Sprintf("missing base blob %s", baseID), nil
		}
		return nil, nil, false, "", object.AttachSourceErrorID(baseID, err)
	}
	if obj.Kind() != object.KindBlob {
		return nil, nil, false, fmt.Sprintf("base object %s is %s, not blob", baseID, obj.Kind()), nil
	}
	data, err := diff.ReaderContentSource(objs).Read(ctx, diff.Side{
		Present: true,
		Path:    fp.Diff.Old.Path,
		Mode:    object.ModeRegular,
		ID:      baseID,
	})
	if err != nil {
		return nil, nil, false, "", err
	}
	memBlob, err := newMemoryBlob(ctx, format, data)
	if err != nil {
		return nil, nil, false, "", err
	}
	return data, memBlob, true, "", nil
}

func isAllZeroHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}

func runThreeWayAttempt(
	ctx context.Context,
	objs object.Reader,
	fp FilePatch,
	origOrdinals []int,
	patchOrd int,
	oursBytes []byte,
	targetMode object.Mode,
	wsRule whitespace.Rule,
	format object.Format,
	directToThreeWay bool,
	opts ApplyOptions,
) threeWayAttempt {
	if shouldSkipThreeWay(fp, directToThreeWay) {
		return threeWayAttempt{
			skipped:   true,
			condition: ConditionThreeWayUnavailable,
			reason:    "three-way merge is skipped for this patch kind",
		}
	}

	baseBytes, stage1Blob, okBase, baseReason, baseErr := resolveThreeWayBaseBlob(ctx, objs, fp, format)
	if baseErr != nil {
		return threeWayAttempt{fatalErr: baseErr}
	}
	if !okBase {
		return threeWayAttempt{
			unavailable: true,
			condition:   ConditionThreeWayUnavailable,
			reason:      baseReason,
		}
	}

	// Synthesize `theirs` in memory by applying the patch directly to `baseBytes`
	// without Reject mode while capturing structured whitespace findings
	// (including BlankAtEOF) and fixed whitespace counts.
	var theirsBytes []byte
	var wsFindings []WhitespaceFinding
	var fixedWS int
	if fp.IsBinary {
		bOut, cond, bReason, okBin := applyBinaryPatchContent(fp.Diff.New.Path, baseBytes, fp, format)
		if !okBin {
			return threeWayAttempt{
				unavailable: true,
				condition:   cond,
				reason:      bReason,
			}
		}
		theirsBytes = bOut
	} else {
		synthOpts := opts
		synthOpts.Reject = false
		fragRes, okFrag := applyTextFragments(fp.Diff.New.Path, patchOrd, baseBytes, fp.Hunks, origOrdinals, targetMode, wsRule, synthOpts, false)
		wsFindings = fragRes.whitespaceFindings
		fixedWS = fragRes.fixedWhitespace
		if !okFrag {
			if fragRes.failedCondition == ConditionWhitespaceError {
				return threeWayAttempt{
					whitespaceRefused: true,
					condition:         ConditionWhitespaceError,
					reason:            fragRes.failedReason,
					wsFindings:        wsFindings,
				}
			}
			return threeWayAttempt{
				unavailable: true,
				condition:   ConditionThreeWayUnavailable,
				reason:      fmt.Sprintf("patch did not apply cleanly to recorded base blob: %s", fragRes.failedReason),
			}
		}
		theirsBytes = fragRes.content
	}

	if err := ctx.Err(); err != nil {
		return threeWayAttempt{fatalErr: err}
	}

	baseCmpBlob := stage1Blob
	if baseCmpBlob == nil {
		var err error
		baseCmpBlob, err = newMemoryBlob(ctx, format, baseBytes)
		if err != nil {
			return threeWayAttempt{fatalErr: err}
		}
	}
	oursBlob, err := newMemoryBlob(ctx, format, oursBytes)
	if err != nil {
		return threeWayAttempt{fatalErr: err}
	}
	theirsBlob, err := newMemoryBlob(ctx, format, theirsBytes)
	if err != nil {
		return threeWayAttempt{fatalErr: err}
	}

	// Trivial blob-ID equality shortcuts.
	if baseCmpBlob.ID() == oursBlob.ID() {
		out := bytes.Clone(theirsBytes)
		return threeWayAttempt{
			wsFindings: wsFindings,
			fixedWS:    fixedWS,
			stages: ThreeWayStages{
				Used:          true,
				DirectToThree: directToThreeWay,
				Clean:         true,
				BaseBlob:      stage1Blob,
				OursBlob:      oursBlob,
				TheirsBlob:    theirsBlob,
				ResultBlob:    theirsBlob,
			},
			hasResultContent: true,
			resultContent:    out,
		}
	}
	if baseCmpBlob.ID() == theirsBlob.ID() || oursBlob.ID() == theirsBlob.ID() {
		out := bytes.Clone(oursBytes)
		return threeWayAttempt{
			wsFindings: wsFindings,
			fixedWS:    fixedWS,
			stages: ThreeWayStages{
				Used:          true,
				DirectToThree: directToThreeWay,
				Clean:         true,
				BaseBlob:      stage1Blob,
				OursBlob:      oursBlob,
				TheirsBlob:    theirsBlob,
				ResultBlob:    oursBlob,
			},
			hasResultContent: true,
			resultContent:    out,
		}
	}

	merger := opts.ThreeWay.Merger
	if merger == nil {
		return threeWayAttempt{
			fatalErr: &InvalidApplyOptionsError{
				Option: "ThreeWay.Merger",
				Reason: "active three-way policy requires a non-nil ThreeWayMerger",
			},
		}
	}

	mergeReq := ThreeWayMergeRequest{
		Path:   fp.Diff.New.Path,
		Base:   bytes.Clone(baseBytes),
		Ours:   bytes.Clone(oursBytes),
		Theirs: bytes.Clone(theirsBytes),
		Favor:  opts.ThreeWay.Favor,
		Union:  opts.ThreeWay.Union,
	}
	mRes, mErr := merger.MergePatchThreeWay(ctx, mergeReq)
	if mErr != nil {
		if errors.Is(mErr, context.Canceled) ||
			errors.Is(mErr, context.DeadlineExceeded) ||
			errors.Is(mErr, ErrInvalidApplyOptions) ||
			errors.Is(mErr, object.ErrStorageFailure) {
			return threeWayAttempt{fatalErr: mErr}
		}
		var pr interface{ IsProgramRefusal() bool }
		if errors.As(mErr, &pr) && pr != nil && pr.IsProgramRefusal() {
			return threeWayAttempt{fatalErr: mErr}
		}
		return threeWayAttempt{
			unavailable: true,
			condition:   ConditionThreeWayUnavailable,
			reason:      fmt.Sprintf("three-way merge execution failed for %q: %v", fp.Diff.New.Path, mErr),
			mergeErr:    mErr,
		}
	}

	stages := ThreeWayStages{
		Used:           true,
		DirectToThree:  directToThreeWay,
		Clean:          mRes.Clean,
		BinaryConflict: mRes.BinaryConflict,
		BaseBlob:       stage1Blob,
		OursBlob:       oursBlob,
		TheirsBlob:     theirsBlob,
		Conflicts:      slices.Clone(mRes.Conflicts),
		Settlements:    slices.Clone(mRes.Settlements),
	}

	if mRes.Clean {
		out := bytes.Clone(mRes.Content)
		if out == nil {
			out = []byte{}
		}
		resBlob, err := newMemoryBlob(ctx, format, out)
		if err != nil {
			return threeWayAttempt{fatalErr: err}
		}
		stages.ResultBlob = resBlob
		return threeWayAttempt{
			wsFindings:       wsFindings,
			fixedWS:          fixedWS,
			stages:           stages,
			hasResultContent: true,
			resultContent:    out,
		}
	}

	// Unresolved conflict: only materialize marker bytes when Presenter is opted
	// into.
	if opts.ThreeWay.Presenter != nil {
		presentReq := ThreeWayMergeRequest{
			Path:   fp.Diff.New.Path,
			Base:   bytes.Clone(baseBytes),
			Ours:   bytes.Clone(oursBytes),
			Theirs: bytes.Clone(theirsBytes),
			Favor:  opts.ThreeWay.Favor,
			Union:  opts.ThreeWay.Union,
		}
		presentRes := ThreeWayMergeResult{
			Clean:          mRes.Clean,
			BinaryConflict: mRes.BinaryConflict,
			Content:        bytes.Clone(mRes.Content),
			Conflicts:      slices.Clone(mRes.Conflicts),
			Settlements:    slices.Clone(mRes.Settlements),
		}
		matBytes, matConflicts, pErr := opts.ThreeWay.Presenter.PresentThreeWayConflict(ctx, presentReq, presentRes)
		if pErr != nil {
			return threeWayAttempt{fatalErr: pErr}
		}
		out := bytes.Clone(matBytes)
		if out == nil {
			out = []byte{}
		}
		resBlob, err := newMemoryBlob(ctx, format, out)
		if err != nil {
			return threeWayAttempt{fatalErr: err}
		}
		stages.ResultBlob = resBlob
		if matConflicts != nil {
			stages.Conflicts = slices.Clone(matConflicts)
		}
		return threeWayAttempt{
			wsFindings:       wsFindings,
			fixedWS:          fixedWS,
			stages:           stages,
			hasResultContent: true,
			resultContent:    out,
		}
	}

	return threeWayAttempt{
		wsFindings:       wsFindings,
		fixedWS:          fixedWS,
		stages:           stages,
		hasResultContent: false,
		resultContent:    nil,
	}
}
