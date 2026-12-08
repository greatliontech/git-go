package merge

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

// StepDisposition classifies the outcome of a clean stateless single-step
// [CherryPick], [Revert], or [RebaseStep] operation.
type StepDisposition string

const (
	// DispositionNone indicates a stopped step (conflict or stopped empty application)
	// that produced no completed commit disposition yet.
	DispositionNone StepDisposition = ""
	// DispositionRewritten indicates a newly prepared rewritten commit.
	DispositionRewritten StepDisposition = "rewritten"
	// DispositionReused indicates fast-forward reuse of the original commit ID.
	DispositionReused StepDisposition = "reused"
	// DispositionEmptyDropped indicates a clean application whose empty result was dropped.
	DispositionEmptyDropped StepDisposition = "empty_dropped"
	// DispositionEmptyKept indicates an originally or newly empty commit kept as an empty commit.
	DispositionEmptyKept StepDisposition = "empty_kept"
)

// Valid reports whether d is a defined [StepDisposition].
func (d StepDisposition) Valid() bool {
	switch d {
	case DispositionNone, DispositionRewritten, DispositionReused, DispositionEmptyDropped, DispositionEmptyKept:
		return true
	default:
		return false
	}
}

// String returns the canonical string form of d.
func (d StepDisposition) String() string { return string(d) }

// EmptyPolicy selects how a formerly non-empty commit whose three-way merge
// produces a tree identical to the current tip's tree is handled.
type EmptyPolicy uint8

const (
	// EmptyStop stops and returns an empty-application result without creating a
	// commit (the plain zero value and the default for cherry-pick, revert, and
	// modified/caller-supplied rebase plans).
	EmptyStop EmptyPolicy = 0
	// EmptyDrop drops the redundant commit cleanly without creating a commit
	// (default for unmodified generated rebase plans without exec steps).
	EmptyDrop EmptyPolicy = 1
	// EmptyKeep prepares and keeps an empty commit (selected by
	// keep-redundant-commits or unmodified rebase plans containing exec steps).
	EmptyKeep EmptyPolicy = 2
)

// Valid reports whether p is a defined [EmptyPolicy].
func (p EmptyPolicy) Valid() bool {
	return p <= EmptyKeep
}

// String returns the canonical name of p.
func (p EmptyPolicy) String() string {
	switch p {
	case EmptyStop:
		return "stop"
	case EmptyDrop:
		return "drop"
	case EmptyKeep:
		return "keep"
	default:
		return fmt.Sprintf("EmptyPolicy(%d)", uint8(p))
	}
}

// ReplayCommitOptions holds resolved commit-preparation options for single-step
// and multi-step replay without duplicating parent or tree fields.
type ReplayCommitOptions struct {
	Author                    *Actor
	Committer                 *Actor
	IdentityResolver          IdentityResolver
	Clock                     object.Clock
	Message                   []byte
	Provenance                MessageProvenance
	Cleanup                   MessageCleanup
	CleanupMode               CleanupMode
	CommentPrefix             string
	Signoff                   bool
	RecordOrigin              bool
	IgnoreDate                bool
	CommitterDateIsAuthorDate bool
	AllowEmptyMessage         bool
	Encoding                  string
	RepairUTF8                bool
	ExtraHeaders              []object.Header
	Signer                    signature.Signer
	SignatureFormats          []signature.Format
	Hooks                     CommitHooks
	ProgramPermission         ProgramPermissionChecker
	Events                    CommitEventSink
	ActionOverride            string
	HistoryMessage            string
}

// DefaultReplayCommitOptions returns standard [ReplayCommitOptions] with
// [CleanupDefault] and `"#"` comment prefix.
func DefaultReplayCommitOptions() ReplayCommitOptions {
	return ReplayCommitOptions{
		CleanupMode:   CleanupDefault,
		CommentPrefix: "#",
	}
}

// CherryPickRequest configures a stateless single-step [CherryPick].
type CherryPickRequest struct {
	// CurrentTip is the current commit onto which Source is picked, or nil for an
	// unborn branch.
	CurrentTip object.Commit
	// Source is the commit being cherry-picked.
	Source object.Commit
	// Mainline is the 1-based parent number required when Source is a merge
	// commit (0 for ordinary single-parent or root commits).
	Mainline int
	// FastForward enables `--ff` fast-forward commit reuse when Source's selected
	// parent equals CurrentTip and no rewrite option is active.
	FastForward bool
	// AllowEmpty permits picking an originally empty commit (and keeping a
	// newly empty result when EmptyResult is EmptyKeep).
	AllowEmpty bool
	// KeepRedundantCommits permits both originally empty and newly empty commits.
	KeepRedundantCommits bool
	// EmptyResult selects stop/drop/keep for a formerly non-empty commit that
	// becomes empty after merging.
	EmptyResult    EmptyPolicy
	Strategy       Strategy
	ScratchContext StrategyScratchContext
	Merge          CommitMergeOptions
	Prepare        ReplayCommitOptions
}

// DefaultCherryPickRequest returns standard [CherryPickRequest] defaults
// (`EmptyStop`, ort tree options, `CleanupDefault`, `"#"` comment prefix, and
// `FastForward: false`).
func DefaultCherryPickRequest() CherryPickRequest {
	return CherryPickRequest{
		EmptyResult: EmptyStop,
		Merge:       DefaultCommitMergeOptions(),
		Prepare:     DefaultReplayCommitOptions(),
	}
}

// DefaultFastForwardCherryPickRequest returns [DefaultCherryPickRequest] with
// `FastForward: true` enabled.
func DefaultFastForwardCherryPickRequest() CherryPickRequest {
	req := DefaultCherryPickRequest()
	req.FastForward = true
	return req
}

// RevertRequest configures a stateless single-step [Revert].
type RevertRequest struct {
	CurrentTip           object.Commit
	Source               object.Commit
	Mainline             int
	AllowEmpty           bool
	KeepRedundantCommits bool
	EmptyResult          EmptyPolicy
	Merge                CommitMergeOptions
	Prepare              ReplayCommitOptions
}

// DefaultRevertRequest returns standard [RevertRequest] defaults (`EmptyStop`,
// ort tree options, `CleanupDefault`, and `"#"` comment prefix).
func DefaultRevertRequest() RevertRequest {
	return RevertRequest{
		EmptyResult: EmptyStop,
		Merge:       DefaultCommitMergeOptions(),
		Prepare:     DefaultReplayCommitOptions(),
	}
}

// RebaseStepRequest configures a stateless single-step [RebaseStep].
type RebaseStepRequest struct {
	CurrentTip           object.Commit
	Source               object.Commit
	Mainline             int
	AllowReuse           bool
	ForceRebase          bool
	KeepInitialEmpty     bool
	AllowEmpty           bool
	KeepRedundantCommits bool
	EmptyResult          EmptyPolicy
	Action               ReplayHistoryKind
	Strategy             Strategy
	ScratchContext       StrategyScratchContext
	Merge                CommitMergeOptions
	Prepare              ReplayCommitOptions
}

// DefaultRebaseStepRequest returns standard [RebaseStepRequest] defaults for an
// unmodified rebase plan (`AllowReuse: true`, `KeepInitialEmpty: true`,
// `EmptyDrop`, `ReplayHistoryRebasePick`, ort tree options, and
// [DefaultReplayCommitOptions]).
func DefaultRebaseStepRequest() RebaseStepRequest {
	return RebaseStepRequest{
		AllowReuse:       true,
		KeepInitialEmpty: true,
		EmptyResult:      EmptyDrop,
		Action:           ReplayHistoryRebasePick,
		Merge:            DefaultCommitMergeOptions(),
		Prepare:          DefaultReplayCommitOptions(),
	}
}

// StepResult holds the completed or stopped result of a stateless single-step
// [CherryPick], [Revert], or [RebaseStep] operation.
type StepResult struct {
	Disposition         StepDisposition
	StoppedEmpty        bool
	OriginallyEmpty     bool
	Tree                object.Tree
	Commit              object.Commit
	Prepared            *PreparedCommit
	Conflicts           []Conflict
	Settlements         []PathSettlement
	Notices             []Notice
	RenameLimit         *RenameLimitNotice
	AssembledMessage    []byte
	Author              object.Identity
	HistoryMessage      string
	SelectedParent      object.Commit
	MaterializedMarkers bool
}

// Clean reports whether the step completed without unresolved merge conflicts
// or a stopped empty application.
func (r StepResult) Clean() bool {
	return len(r.Conflicts) == 0 && !r.StoppedEmpty
}

type internalStepKind uint8

const (
	stepKindCherryPick internalStepKind = 1
	stepKindRevert     internalStepKind = 2
	stepKindRebasePick internalStepKind = 3
)

// CherryPick executes a stateless single-step cherry-pick over pure
// [object.Reader], [object.Commit], and [object.Tree] capabilities with zero
// index, worktree, reference, or state-file I/O.
func CherryPick(
	ctx context.Context,
	objs object.Reader,
	req CherryPickRequest,
) (StepResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in CherryPick is misuse")
	}
	if req.FastForward && (req.Prepare.Message != nil || req.Prepare.Signoff || req.Prepare.RecordOrigin) {
		return StepResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "FastForward",
			Reason:   "fast-forward cherry-pick cannot be combined with explicit message replacement, signoff, or origin recording",
		}
	}
	return runStatelessStep(ctx, objs, statelessStepParams{
		kind:                 stepKindCherryPick,
		currentTip:           req.CurrentTip,
		source:               req.Source,
		mainline:             req.Mainline,
		allowReuse:           req.FastForward,
		keepInitialEmpty:     req.AllowEmpty || req.KeepRedundantCommits || req.EmptyResult == EmptyKeep,
		allowInitialEmptyErr: true,
		allowEmptyResult:     req.AllowEmpty || req.KeepRedundantCommits,
		keepRedundant:        req.KeepRedundantCommits,
		emptyPolicy:          req.EmptyResult,
		historyKind:          ReplayHistoryCherryPick,
		strategy:             req.Strategy,
		scratchCtx:           req.ScratchContext,
		mergeOpts:            req.Merge,
		prepOpts:             req.Prepare,
		skipVerifyHooks:      true,
	})
}

// Revert executes a stateless single-step revert over pure [object.Reader],
// [object.Commit], and [object.Tree] capabilities with zero index, worktree,
// reference, or state-file I/O.
func Revert(
	ctx context.Context,
	objs object.Reader,
	req RevertRequest,
) (StepResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in Revert is misuse")
	}
	return runStatelessStep(ctx, objs, statelessStepParams{
		kind:                 stepKindRevert,
		currentTip:           req.CurrentTip,
		source:               req.Source,
		mainline:             req.Mainline,
		allowReuse:           false,
		keepInitialEmpty:     req.AllowEmpty || req.KeepRedundantCommits || req.EmptyResult == EmptyKeep,
		allowInitialEmptyErr: false,
		allowEmptyResult:     req.AllowEmpty || req.KeepRedundantCommits,
		keepRedundant:        req.KeepRedundantCommits,
		emptyPolicy:          req.EmptyResult,
		historyKind:          ReplayHistoryRevert,
		mergeOpts:            req.Merge,
		prepOpts:             req.Prepare,
		skipVerifyHooks:      true,
	})
}

// RebaseStep executes a stateless single-step rebase commit replay over pure
// [object.Reader], [object.Commit], and [object.Tree] capabilities with zero
// todo cursor, index, worktree, reference, or state-file I/O.
func RebaseStep(
	ctx context.Context,
	objs object.Reader,
	req RebaseStepRequest,
) (StepResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in RebaseStep is misuse")
	}
	histKind := req.Action
	if histKind == "" {
		histKind = ReplayHistoryRebasePick
	}
	return runStatelessStep(ctx, objs, statelessStepParams{
		kind:                 stepKindRebasePick,
		currentTip:           req.CurrentTip,
		source:               req.Source,
		mainline:             req.Mainline,
		allowReuse:           req.AllowReuse && !req.ForceRebase,
		keepInitialEmpty:     req.KeepInitialEmpty || req.AllowEmpty || req.KeepRedundantCommits || req.EmptyResult == EmptyKeep,
		allowInitialEmptyErr: false,
		allowEmptyResult:     req.AllowEmpty || req.KeepRedundantCommits,
		keepRedundant:        req.KeepRedundantCommits,
		emptyPolicy:          req.EmptyResult,
		historyKind:          histKind,
		strategy:             req.Strategy,
		scratchCtx:           req.ScratchContext,
		mergeOpts:            req.Merge,
		prepOpts:             req.Prepare,
		skipVerifyHooks:      histKind != ReplayHistoryRebaseReword,
	})
}

type statelessStepParams struct {
	kind                 internalStepKind
	currentTip           object.Commit
	source               object.Commit
	mainline             int
	allowReuse           bool
	keepInitialEmpty     bool
	allowInitialEmptyErr bool
	allowEmptyResult     bool
	keepRedundant        bool
	emptyPolicy          EmptyPolicy
	historyKind          ReplayHistoryKind
	strategy             Strategy
	scratchCtx           StrategyScratchContext
	mergeOpts            CommitMergeOptions
	prepOpts             ReplayCommitOptions
	skipVerifyHooks      bool
}

func runStatelessStep(
	ctx context.Context,
	objs object.Reader,
	p statelessStepParams,
) (StepResult, error) {
	if p.mainline < 0 {
		return StepResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "Mainline",
			Reason:   fmt.Sprintf("mainline must be nonnegative, got %d", p.mainline),
		}
	}
	if !p.emptyPolicy.Valid() {
		return StepResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "EmptyResult",
			Reason:   fmt.Sprintf("invalid empty policy %d", uint8(p.emptyPolicy)),
		}
	}
	if objs == nil {
		return StepResult{}, &InvalidMergeOptionsError{
			Option: "Objects",
			Reason: "object.Reader must not be nil",
		}
	}
	var format object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
		format = f.Format()
	}
	if err := admitCommitArg(objs, p.source, &format, "Source"); err != nil {
		return StepResult{}, err
	}
	if p.currentTip != nil {
		if err := admitCommitArg(objs, p.currentTip, &format, "CurrentTip"); err != nil {
			return StepResult{}, err
		}
	}
	if !p.prepOpts.CleanupMode.Valid() {
		return StepResult{}, &InvalidCommitOptionsError{
			Option: "CleanupMode",
			Value:  p.prepOpts.CleanupMode.String(),
			Reason: "cleanup mode must be verbatim, whitespace, strip, scissors, or default",
		}
	}
	if p.prepOpts.CommentPrefix != "" {
		if err := ValidateCommentPrefix(p.prepOpts.CommentPrefix); err != nil {
			return StepResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return StepResult{}, err
	}

	source := bindRealCommitIfUnbound(p.source, objs)
	var currentTip object.Commit
	if p.currentTip != nil {
		currentTip = bindRealCommitIfUnbound(p.currentTip, objs)
	}

	parents, err := source.Parents(ctx)
	if err != nil {
		return StepResult{}, object.AttachSourceErrorID(source.ID(), err)
	}

	var selectedParent object.Commit
	isMergeSource := len(parents) > 1
	if isMergeSource {
		if p.mainline <= 0 {
			return StepResult{}, &InvalidSequenceError{
				Position: -1,
				Input:    "Mainline",
				Reason:   fmt.Sprintf("commit %s is a merge but no mainline option was given", source.ID()),
			}
		}
		if p.mainline > len(parents) {
			return StepResult{}, &InvalidSequenceError{
				Position: -1,
				Input:    "Mainline",
				Reason:   fmt.Sprintf("commit %s does not have parent %d (has %d parents)", source.ID(), p.mainline, len(parents)),
			}
		}
		selectedParent = bindRealCommitIfUnbound(parents[p.mainline-1], objs)
	} else if len(parents) == 1 {
		if p.mainline > 1 {
			return StepResult{}, &InvalidSequenceError{
				Position: -1,
				Input:    "Mainline",
				Reason:   fmt.Sprintf("commit %s does not have parent %d (has 1 parent)", source.ID(), p.mainline),
			}
		}
		selectedParent = bindRealCommitIfUnbound(parents[0], objs)
	} else if p.mainline > 0 {
		return StepResult{}, &InvalidSequenceError{
			Position: -1,
			Input:    "Mainline",
			Reason:   fmt.Sprintf("root commit %s has 0 parents; mainline %d is out of range", source.ID(), p.mainline),
		}
	}

	// Evaluate fast-forward reuse eligibility.
	if p.allowReuse && p.kind != stepKindRevert && p.mainline == 0 &&
		canReuseOriginalCommit(currentTip, selectedParent, p.prepOpts) {
		srcTree, tErr := source.Tree(ctx)
		if tErr != nil {
			return StepResult{}, object.AttachSourceErrorID(source.ID(), tErr)
		}
		srcAuth, aErr := source.Author(ctx)
		if aErr != nil {
			return StepResult{}, object.AttachSourceErrorID(source.ID(), aErr)
		}
		srcMsg, mErr := readCommitMessageBytes(ctx, source)
		if mErr != nil {
			return StepResult{}, mErr
		}
		histMsg := FormatReplayHistoryMessage(
			p.historyKind,
			srcMsg,
			true,
			p.prepOpts.ActionOverride,
			p.prepOpts.HistoryMessage,
		)
		return StepResult{
			Disposition:      DispositionReused,
			Tree:             srcTree,
			Commit:           source,
			AssembledMessage: srcMsg,
			Author:           srcAuth,
			HistoryMessage:   histMsg,
			SelectedParent:   selectedParent,
		}, nil
	}

	sourceTree, err := source.Tree(ctx)
	if err != nil {
		return StepResult{}, object.AttachSourceErrorID(source.ID(), err)
	}
	var parentTree object.Tree
	if selectedParent != nil {
		parentTree, err = selectedParent.Tree(ctx)
		if err != nil {
			return StepResult{}, object.AttachSourceErrorID(selectedParent.ID(), err)
		}
	}
	emptyTreeObj, err := object.NewTree(ctx, format, nil)
	if err != nil {
		return StepResult{}, err
	}
	emptyTreeID := emptyTreeObj.ID()

	var currentTree object.Tree
	if currentTip != nil {
		currentTree, err = currentTip.Tree(ctx)
		if err != nil {
			return StepResult{}, object.AttachSourceErrorID(currentTip.ID(), err)
		}
	} else {
		currentTree = emptyTreeObj
	}

	parentComparisonID := emptyTreeID
	if parentTree != nil {
		parentComparisonID = parentTree.ID()
	}
	originallyEmpty := sourceTree.ID() == parentComparisonID

	// Evaluate initial empty-commit policy before or at tree merge.
	if originallyEmpty && p.kind != stepKindRevert && !p.keepInitialEmpty {
		if p.allowInitialEmptyErr {
			return StepResult{}, &EmptyCommitRefusedError{
				TreeID:   currentTree.ID(),
				ParentID: commitIDOrZero(currentTip),
			}
		}
		return StepResult{
			Disposition:     DispositionEmptyDropped,
			OriginallyEmpty: true,
			Tree:            currentTree,
			SelectedParent:  selectedParent,
		}, nil
	}

	// Assemble base/ours/theirs for 3-way merge.
	var baseTree, theirsTree object.Tree
	baseAbbrev := formatSoleBaseLabel(source.ID(), p.mergeOpts)
	var baseLabel, oursLabel, theirsLabel string
	srcMsgRaw, err := readCommitMessageBytes(ctx, source)
	if err != nil {
		return StepResult{}, err
	}
	srcSubject := extractFirstLineSubject(srcMsgRaw)
	shortSrc := formatShortCommitLabel(source.ID(), srcSubject, p.mergeOpts)

	if p.kind == stepKindRevert {
		baseTree = sourceTree
		theirsTree = parentTree
		baseLabel = shortSrc
		oursLabel = "HEAD"
		if selectedParent == nil {
			theirsLabel = "empty tree"
		} else {
			if _, pErr := readCommitMessageBytes(ctx, selectedParent); pErr != nil {
				return StepResult{}, pErr
			}
			theirsLabel = "parent of " + shortSrc
		}
	} else {
		baseTree = parentTree
		theirsTree = sourceTree
		if selectedParent == nil {
			baseLabel = "empty tree"
		} else {
			baseLabel = "parent of " + shortSrc
		}
		oursLabel = "HEAD"
		theirsLabel = shortSrc
	}
	_ = baseAbbrev

	tOpts := p.mergeOpts.Tree
	if tOpts.BaseLabel == "" {
		tOpts.BaseLabel = baseLabel
	}
	if tOpts.OursLabel == "" {
		tOpts.OursLabel = oursLabel
	}
	if tOpts.TheirsLabel == "" {
		tOpts.TheirsLabel = theirsLabel
	}

	tRes, err := executeStepTreeMerge(ctx, format, objs, p.kind, baseTree, currentTree, theirsTree, tOpts, p.mergeOpts, p.strategy, p.scratchCtx)
	if err != nil {
		return StepResult{}, err
	}

	// Assemble commit message & author metadata (used both when clean and when stopped/conflicted).
	assembledMsg, resolvedAuthor, msgProv, sourceCommitID, err := assembleStepMessageAndAuthor(ctx, source, selectedParent, isMergeSource, srcMsgRaw, srcSubject, p)
	if err != nil {
		return StepResult{}, err
	}

	if !tRes.Clean() {
		return StepResult{
			Disposition:         DispositionNone,
			OriginallyEmpty:     originallyEmpty,
			Tree:                tRes.Tree,
			Conflicts:           tRes.Conflicts,
			Settlements:         tRes.Settlements,
			Notices:             tRes.Notices,
			RenameLimit:         tRes.RenameLimit,
			AssembledMessage:    assembledMsg,
			Author:              resolvedAuthor,
			SelectedParent:      selectedParent,
			MaterializedMarkers: tRes.MaterializedMarkers,
		}, nil
	}

	currentComparisonID := emptyTreeID
	if currentTip != nil {
		currentComparisonID = currentTree.ID()
	}
	newlyEmpty := !originallyEmpty && tRes.TreeID() == currentComparisonID
	effEmptyPolicy := p.emptyPolicy
	if p.keepRedundant {
		effEmptyPolicy = EmptyKeep
	}

	if newlyEmpty {
		switch effEmptyPolicy {
		case EmptyDrop:
			return StepResult{
				Disposition:         DispositionEmptyDropped,
				Tree:                tRes.Tree,
				Settlements:         tRes.Settlements,
				Notices:             tRes.Notices,
				RenameLimit:         tRes.RenameLimit,
				AssembledMessage:    assembledMsg,
				Author:              resolvedAuthor,
				SelectedParent:      selectedParent,
				MaterializedMarkers: tRes.MaterializedMarkers,
			}, nil
		case EmptyStop:
			return StepResult{
				Disposition:         DispositionNone,
				StoppedEmpty:        true,
				Tree:                tRes.Tree,
				Settlements:         tRes.Settlements,
				Notices:             tRes.Notices,
				RenameLimit:         tRes.RenameLimit,
				AssembledMessage:    assembledMsg,
				Author:              resolvedAuthor,
				SelectedParent:      selectedParent,
				MaterializedMarkers: tRes.MaterializedMarkers,
			}, nil
		case EmptyKeep:
			// Proceed to prepare empty commit below.
		}
	}

	// Prepare in-memory commit.
	prepReq, err := buildStepPrepareCommitRequest(ctx, tRes.Tree, currentTip, resolvedAuthor, assembledMsg, msgProv, sourceCommitID, originallyEmpty || newlyEmpty || p.allowEmptyResult, p)
	if err != nil {
		return StepResult{}, err
	}
	prepared, err := PrepareCommit(ctx, objs, prepReq)
	if err != nil {
		return StepResult{}, err
	}

	disp := DispositionRewritten
	if originallyEmpty || newlyEmpty {
		disp = DispositionEmptyKept
	}
	histMsg := FormatReplayHistoryMessage(
		p.historyKind,
		prepared.FinalMessage,
		false,
		p.prepOpts.ActionOverride,
		p.prepOpts.HistoryMessage,
	)
	return StepResult{
		Disposition:         disp,
		OriginallyEmpty:     originallyEmpty,
		Tree:                tRes.Tree,
		Commit:              prepared.Commit,
		Prepared:            &prepared,
		Settlements:         tRes.Settlements,
		Notices:             tRes.Notices,
		RenameLimit:         tRes.RenameLimit,
		AssembledMessage:    prepared.FinalMessage,
		Author:              prepared.Author,
		HistoryMessage:      histMsg,
		SelectedParent:      selectedParent,
		MaterializedMarkers: tRes.MaterializedMarkers,
	}, nil
}

func canReuseOriginalCommit(currentTip, selectedParent object.Commit, prep ReplayCommitOptions) bool {
	if (currentTip == nil) != (selectedParent == nil) {
		return false
	}
	if currentTip != nil && currentTip.ID() != selectedParent.ID() {
		return false
	}
	if prep.Message != nil ||
		prep.Signoff ||
		prep.RecordOrigin ||
		prep.IgnoreDate ||
		prep.CommitterDateIsAuthorDate ||
		prep.Author != nil ||
		prep.Signer != nil ||
		len(prep.ExtraHeaders) > 0 {
		return false
	}
	return true
}

func commitIDOrZero(c object.Commit) object.ID {
	if c == nil {
		return object.ID{}
	}
	return c.ID()
}

func extractFirstLineSubject(msg []byte) string {
	trimmed := bytes.TrimLeft(msg, "\r\n")
	line, _, _ := strings.Cut(string(trimmed), "\n")
	return strings.TrimRight(line, "\r")
}

func decodeCommitBytesToUTF8(raw []byte, enc string, hasEnc bool) []byte {
	if !hasEnc || IsUTF8CommitEncoding(enc) {
		out, _ := RepairUTF8Bytes(raw)
		return out
	}
	norm := strings.ToLower(strings.TrimSpace(enc))
	switch norm {
	case "iso-8859-1", "iso8859-1", "iso_8859-1", "latin1", "latin-1":
		var sb strings.Builder
		sb.Grow(len(raw) * 2)
		for _, b := range raw {
			sb.WriteRune(rune(b))
		}
		return []byte(sb.String())
	default:
		out, _ := RepairUTF8Bytes(raw)
		return out
	}
}

func formatOnelineParagraphSubject(utf8Msg []byte) string {
	var parts []string
	started := false
	for rem := utf8Msg; len(rem) > 0; {
		nl := bytes.IndexByte(rem, '\n')
		var line []byte
		if nl < 0 {
			line = rem
			rem = nil
		} else {
			line = rem[:nl]
			rem = rem[nl+1:]
		}
		trimmedRight := strings.TrimRight(string(line), " \t\r")
		if strings.TrimSpace(trimmedRight) == "" {
			if started {
				break
			}
			continue
		}
		started = true
		parts = append(parts, trimmedRight)
	}
	return strings.Join(parts, " ")
}

func readNormalizedCommitSubject(ctx context.Context, c object.Commit) (string, error) {
	msgBytes, err := readCommitMessageBytes(ctx, c)
	if err != nil {
		return "", err
	}
	enc, hasEnc, eErr := c.Encoding(ctx)
	if eErr != nil {
		return "", object.AttachSourceErrorID(c.ID(), eErr)
	}
	utf8Bytes := decodeCommitBytesToUTF8(msgBytes, enc, hasEnc)
	return formatOnelineParagraphSubject(utf8Bytes), nil
}

func formatShortCommitLabel(id object.ID, subject string, opts CommitMergeOptions) string {
	short := formatSoleBaseLabel(id, opts)
	if subject == "" {
		return short
	}
	return short + " (" + subject + ")"
}

func executeStepTreeMerge(
	ctx context.Context,
	format object.Format,
	objs object.Reader,
	kind internalStepKind,
	baseTree, oursTree, theirsTree object.Tree,
	tOpts TreeOptions,
	cOpts CommitMergeOptions,
	strat Strategy,
	scratchCtx StrategyScratchContext,
) (TreeResult, error) {
	// Revert always uses ort even if another strategy was supplied.
	if kind == stepKindRevert || strat == nil {
		applied, err := cOpts.StrategyOverrides.Apply(tOpts)
		if err != nil {
			return TreeResult{}, err
		}
		return Trees(ctx, objs, baseTree, oursTree, theirsTree, applied)
	}
	switch strat.Name() {
	case StrategyNameOrt, StrategyNameRecursive:
		applied, err := cOpts.StrategyOverrides.Apply(tOpts)
		if err != nil {
			return TreeResult{}, err
		}
		return Trees(ctx, objs, baseTree, oursTree, theirsTree, applied)
	case StrategyNameSubtree:
		applied, err := cOpts.StrategyOverrides.Apply(tOpts)
		if err != nil {
			return TreeResult{}, err
		}
		if applied.SubtreePrefix == "" {
			applied.SubtreeAuto = true
		}
		return Trees(ctx, objs, baseTree, oursTree, theirsTree, applied)
	}

	emptyTree, err := object.NewTree(ctx, format, nil)
	if err != nil {
		return TreeResult{}, err
	}
	if baseTree == nil {
		baseTree = emptyTree
	}
	if theirsTree == nil {
		theirsTree = emptyTree
	}
	vBase, err := NewVirtualCommit(ctx, format, baseTree)
	if err != nil {
		return TreeResult{}, err
	}
	vOurs, err := NewVirtualCommit(ctx, format, oursTree, vBase)
	if err != nil {
		return TreeResult{}, err
	}
	vTheirs, err := NewVirtualCommit(ctx, format, theirsTree, vBase)
	if err != nil {
		return TreeResult{}, err
	}
	mergedOpts := cOpts
	mergedOpts.Tree = tOpts
	mergedOpts.Bases = []object.Commit{vBase}
	sRes, _, err := RunStrategies(ctx, objs, []Strategy{strat}, StrategyRequest{
		Ours:           vOurs,
		Heads:          []object.Commit{vTheirs},
		HeadLabels:     []string{tOpts.TheirsLabel},
		Options:        mergedOpts,
		ScratchContext: scratchCtx,
	})
	if err != nil {
		return TreeResult{}, err
	}
	if sRes.Status == StrategyConflicted && sRes.TreeResult.Clean() {
		return TreeResult{}, &InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   strat.Name(),
			Check:  "conflicted_without_conflicts",
			Detail: "strategy reported StrategyConflicted with an empty conflict set",
		}
	}
	return sRes.TreeResult, nil
}

func assembleStepMessageAndAuthor(
	ctx context.Context,
	source object.Commit,
	selectedParent object.Commit,
	isMergeSource bool,
	srcMsgRaw []byte,
	srcSubject string,
	p statelessStepParams,
) (msg []byte, author object.Identity, prov MessageProvenance, srcID object.ID, err error) {
	if p.kind == stepKindRevert {
		if p.prepOpts.Author != nil || p.prepOpts.IdentityResolver != nil {
			author, err = resolveActorIdentity(ctx, p.prepOpts.Author, IdentityAuthor, p.prepOpts.IdentityResolver, p.prepOpts.Clock)
			if err != nil {
				return nil, object.Identity{}, "", object.ID{}, err
			}
		} else if p.prepOpts.Committer != nil {
			author, err = resolveActorIdentity(ctx, p.prepOpts.Committer, IdentityAuthor, p.prepOpts.IdentityResolver, p.prepOpts.Clock)
			if err != nil {
				return nil, object.Identity{}, "", object.ID{}, err
			}
		}
		if p.prepOpts.Message != nil {
			msg = bytes.Clone(p.prepOpts.Message)
			prov = p.prepOpts.Provenance
			if prov == "" {
				prov = ProvenanceMessage
			}
		} else {
			var parID object.ID
			if selectedParent != nil {
				parID = selectedParent.ID()
			}
			msg = FormatRevertMessage(srcSubject, source.ID(), isMergeSource, parID)
			prov = p.prepOpts.Provenance
		}
	} else {
		srcAuth, aErr := source.Author(ctx)
		if aErr != nil {
			return nil, object.Identity{}, "", object.ID{}, object.AttachSourceErrorID(source.ID(), aErr)
		}
		if p.prepOpts.Author != nil {
			author, err = resolveActorIdentity(ctx, p.prepOpts.Author, IdentityAuthor, p.prepOpts.IdentityResolver, p.prepOpts.Clock)
			if err != nil {
				return nil, object.Identity{}, "", object.ID{}, err
			}
		} else {
			author = srcAuth
			if p.prepOpts.IgnoreDate {
				if p.prepOpts.Clock == nil {
					return nil, object.Identity{}, "", object.ID{}, &NoIdentityError{
						Role:   IdentityAuthor,
						Reason: "IgnoreDate requires a non-nil Clock when Author.When is omitted",
					}
				}
				author.When = recordedTimeFromClock(p.prepOpts.Clock)
			}
		}
		if p.prepOpts.Message != nil {
			msg = bytes.Clone(p.prepOpts.Message)
			prov = p.prepOpts.Provenance
			if prov == "" {
				prov = ProvenanceMessage
			}
		} else {
			msg = bytes.Clone(srcMsgRaw)
			prov = p.prepOpts.Provenance
			if prov == "" {
				prov = ProvenanceCommit
				srcID = source.ID()
			}
		}
	}

	cp := p.prepOpts.CommentPrefix
	if cp == "" {
		cp = "#"
	}
	if p.prepOpts.RecordOrigin && p.kind != stepKindRevert {
		msg = AppendOriginLine(msg, "(cherry picked from commit "+source.ID().String()+")", cp)
	}
	return msg, author, prov, srcID, nil
}

func buildStepPrepareCommitRequest(
	ctx context.Context,
	tree object.Tree,
	currentTip object.Commit,
	resolvedAuthor object.Identity,
	assembledMsg []byte,
	prov MessageProvenance,
	srcCommitID object.ID,
	allowEmpty bool,
	p statelessStepParams,
) (PrepareCommitRequest, error) {
	var parents []object.Commit
	if currentTip != nil {
		parents = []object.Commit{currentTip}
	}

	var authorPtr *Actor
	if resolvedAuthor.Name != "" || resolvedAuthor.Email != "" {
		a := ActorFromIdentity(resolvedAuthor)
		authorPtr = a
	} else {
		authorPtr = p.prepOpts.Author
	}

	committerActor := p.prepOpts.Committer
	if p.prepOpts.CommitterDateIsAuthorDate {
		commIdent, err := resolveActorIdentity(ctx, p.prepOpts.Committer, IdentityCommitter, p.prepOpts.IdentityResolver, p.prepOpts.Clock)
		if err != nil {
			// If Author was not yet resolved (e.g. Revert), resolve Author first for its timestamp.
			return PrepareCommitRequest{}, err
		}
		if authorPtr != nil && authorPtr.When != nil {
			whenCopy := *authorPtr.When
			commIdent.When = whenCopy
		} else {
			authIdent, aErr := resolveActorIdentity(ctx, authorPtr, IdentityAuthor, p.prepOpts.IdentityResolver, p.prepOpts.Clock)
			if aErr != nil {
				return PrepareCommitRequest{}, aErr
			}
			authorPtr = ActorFromIdentity(authIdent)
			commIdent.When = authIdent.When
		}
		committerActor = ActorFromIdentity(commIdent)
	}

	cleanupMode := p.prepOpts.CleanupMode
	commentPrefix := p.prepOpts.CommentPrefix
	if commentPrefix == "" && (cleanupMode == CleanupStrip || cleanupMode == CleanupScissors) {
		commentPrefix = "#"
	}

	return PrepareCommitRequest{
		Tree:              tree,
		Parents:           parents,
		Author:            authorPtr,
		Committer:         committerActor,
		IdentityResolver:  p.prepOpts.IdentityResolver,
		Clock:             p.prepOpts.Clock,
		Message:           assembledMsg,
		Provenance:        prov,
		SourceCommitID:    srcCommitID,
		Cleanup:           p.prepOpts.Cleanup,
		CleanupMode:       cleanupMode,
		CommentPrefix:     commentPrefix,
		Signoff:           p.prepOpts.Signoff,
		AllowEmpty:        allowEmpty,
		AllowEmptyMessage: p.prepOpts.AllowEmptyMessage,
		NoVerify:          p.skipVerifyHooks,
		Encoding:          p.prepOpts.Encoding,
		RepairUTF8:        p.prepOpts.RepairUTF8,
		ExtraHeaders:      slices.Clone(p.prepOpts.ExtraHeaders),
		Signer:            p.prepOpts.Signer,
		SignatureFormats:  slices.Clone(p.prepOpts.SignatureFormats),
		Hooks:             p.prepOpts.Hooks,
		ProgramPermission: p.prepOpts.ProgramPermission,
		Events:            p.prepOpts.Events,
	}, nil
}

func readCommitMessageBytes(ctx context.Context, c object.Commit) ([]byte, error) {
	return object.ReadCommitMessageBytes(ctx, c)
}

func recordedTimeFromClock(clock object.Clock) object.RecordedTime {
	now := clock.Now()
	_, zoneSec := now.Zone()
	return object.RecordedTime{
		Seconds:       now.Unix(),
		OffsetMinutes: int16(zoneSec / 60),
	}
}
