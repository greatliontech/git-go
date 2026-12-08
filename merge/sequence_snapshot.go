package merge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// TargetSnapshot is a pure value projection of a [Target] free of
// live [object.Commit] handles.
type TargetSnapshot struct {
	Label    string
	CommitID object.ID
}

// InstructionSnapshot is a pure value projection of an [Instruction] free of
// live [object.Commit] handles.
type InstructionSnapshot struct {
	Kind            InstructionKind
	CommitID        object.ID
	Subject         string
	OriginallyEmpty bool
	Message         []byte
	FixupFlag       FixupFlag
	Command         []byte
	Label           string
	NewRoot         bool
	MergeFlag       Flag
	MergeTargets    []TargetSnapshot
	Ref             reference.Name
	MailStepIndex   int
	RawLine         []byte
}

// GeneratedObjectSnapshot is a pure value projection of an in-memory generated
// Git object (`ID`, `Kind`, and raw uncompressed payload `Data`).
type GeneratedObjectSnapshot struct {
	ID   object.ID
	Kind object.Kind
	Data []byte
}

// ResolvedRefBinding records a single resolved final reference target and
// compare-and-swap precondition on a [SequenceSnapshot].
type ResolvedRefBinding struct {
	Ref         reference.Name
	Expectation reference.Expectation
}

// CombinedChainSnapshot is a pure value snapshot of an active squash/fixup
// combination chain inside a paused [SequenceResume].
type CombinedChainSnapshot struct {
	BaseParentIDs []object.ID
	FirstAuthor   object.Identity
	OriginalIDs   []object.ID
	Entries       []SquashTemplateEntry
	ActiveMessage []byte
	LastCommitID  object.ID
	CreatedIdx    int
}

// SequenceOptionsSnapshot is the pure serializable value projection of a
// [SequenceResume]'s resolved [SequenceOptions], free of live object or
// callback interfaces. Runtime callbacks (custom strategies, clocks, signers,
// hooks, content drivers, or attribute resolvers) are supplied via
// [SequenceRuntime] on [RehydrateSequenceResume].
type SequenceOptionsSnapshot struct {
	Mainline             int
	AllowReuse           bool
	ForceRebase          bool
	KeepInitialEmpty     bool
	AllowEmpty           bool
	KeepRedundantCommits bool
	EmptyResult          EmptyPolicy
	RescheduleFailedExec bool
	MissingPolicy        MissingCommitsPolicy
	StrategyName         string

	BaseAbbrevLen  int
	BaseAbbrevByID map[object.ID]int
	BaseIDs        []object.ID

	DetectRenames        bool
	SimilarityMinimum    int
	BasenameFactor       int
	RenameLimit          int
	DirectoryRenames     DirectoryRenamePolicy
	MaterializeConflicts bool
	Renormalize          bool
	BaseLabel            string
	OursLabel            string
	TheirsLabel          string
	SubtreeAuto          bool
	SubtreePrefix        string

	AlgorithmName   string
	WhitespaceFlags lines.WhitespaceFlags
	IndentHeuristic bool
	ContentProfile  mergetext.Profile
	Classification  mergetext.Classification
	MaxInputSize    opt.Val[int64]
	ConflictStyle   mergetext.ConflictStyle
	MarkerSize      int
	Favor           mergetext.Favor
	MaxResultSize   opt.Val[int64]

	OverrideFavor         mergetext.Favor
	OverrideWhitespace    lines.WhitespaceFlags
	OverrideRenormalize   RenormalizeOverrideMode
	OverrideRenames       RenameOverrideMode
	OverrideRenameScore   int
	OverrideSubtree       SubtreeOverrideMode
	OverrideSubtreePrefix string
	OverrideAlgorithmName string

	Author                    *Actor
	Committer                 *Actor
	Message                   []byte
	Provenance                MessageProvenance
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
	ActionOverride            string
	HistoryMessage            string

	HistoryMode  reflog.HistoryMode
	HistoryActor *Actor
}

// HookReportSnapshot is a pure value projection of a [HookReport] free of
// `error` interface values.
type HookReportSnapshot struct {
	Role         HookRole
	Ran          bool
	Skipped      bool
	Output       []byte
	ErrorMessage string
}

// SequenceStepOutcomeSnapshot is a pure value projection of a
// [SequenceStepOutcome] free of `error` interface values.
type SequenceStepOutcomeSnapshot struct {
	Position       int
	Kind           InstructionKind
	SourceID       object.ID
	Disposition    StepDisposition
	ResultCommitID object.ID
	ResultTreeID   object.ID
	Label          string
	Ref            reference.Name
	HistoryMessage string
	Settlements    []PathSettlement
	Notices        []Notice
	HookReports    []HookReportSnapshot
}

// SequenceSnapshot is a pure, store-detached value projection of a paused
// [SequenceResume] containing zero interface fields, suitable for persisting
// across process boundaries (such as database rows, JSON/gob/proto payloads, or
// administrative state files) and rehydrating via [RehydrateSequenceResume].
type SequenceSnapshot struct {
	Format                object.Format
	Kind                  SequenceKind
	Instructions          []InstructionSnapshot
	Cursor                int
	CurrentTipID          object.ID
	PreStepTipID          object.ID
	OntoID                object.ID
	SyntheticOntoCommitID object.ID
	SyntheticOntoTreeID   object.ID
	OriginalTipID         object.ID
	StopReason            SequenceStopReason
	PendingStep           *InstructionSnapshot
	PendingMessage        []byte
	PendingAuthor         object.Identity
	PendingTreeID         object.ID
	PendingConflicts      []Conflict
	PendingCreatedCommit  bool
	Labels                map[string]object.ID
	Combined              *CombinedChainSnapshot
	CompletedSteps        []SequenceStepOutcomeSnapshot
	CreatedCommitIDs      []object.ID
	Replacements          []ReplacementRecord
	UpdateRefIntents      []SequenceRefIntent
	Branch                *ResolvedRefBinding
	OrigHead              *ResolvedRefBinding
	Options               SequenceOptionsSnapshot
	GeneratedObjects      []GeneratedObjectSnapshot
	BorrowedDependencyIDs []object.ID
	PersistedObjects      []PersistedObject
	LastHistoryMessage    string
}

func snapshotStepOutcomes(in []SequenceStepOutcome) []SequenceStepOutcomeSnapshot {
	if len(in) == 0 {
		return nil
	}
	out := make([]SequenceStepOutcomeSnapshot, len(in))
	for i, cs := range in {
		var hrs []HookReportSnapshot
		if len(cs.HookReports) > 0 {
			hrs = make([]HookReportSnapshot, len(cs.HookReports))
			for j, hr := range cs.HookReports {
				errMsg := ""
				if hr.Err != nil {
					errMsg = hr.Err.Error()
				}
				hrs[j] = HookReportSnapshot{
					Role:         hr.Role,
					Ran:          hr.Ran,
					Skipped:      hr.Skipped,
					Output:       bytes.Clone(hr.Output),
					ErrorMessage: errMsg,
				}
			}
		}
		notices := make([]Notice, len(cs.Notices))
		for j, n := range cs.Notices {
			notices[j] = Notice{Type: n.Type, Paths: slices.Clone(n.Paths)}
		}
		out[i] = SequenceStepOutcomeSnapshot{
			Position:       cs.Position,
			Kind:           cs.Kind,
			SourceID:       cs.SourceID,
			Disposition:    cs.Disposition,
			ResultCommitID: cs.ResultCommitID,
			ResultTreeID:   cs.ResultTreeID,
			Label:          cs.Label,
			Ref:            cs.Ref,
			HistoryMessage: cs.HistoryMessage,
			Settlements:    cloneSettlements(cs.Settlements),
			Notices:        notices,
			HookReports:    hrs,
		}
	}
	return out
}

func rehydrateStepOutcomes(in []SequenceStepOutcomeSnapshot) []SequenceStepOutcome {
	if len(in) == 0 {
		return nil
	}
	out := make([]SequenceStepOutcome, len(in))
	for i, cs := range in {
		var hrs []HookReport
		if len(cs.HookReports) > 0 {
			hrs = make([]HookReport, len(cs.HookReports))
			for j, hr := range cs.HookReports {
				var errVal error
				if hr.ErrorMessage != "" {
					errVal = errors.New(hr.ErrorMessage)
				}
				hrs[j] = HookReport{
					Role:    hr.Role,
					Ran:     hr.Ran,
					Skipped: hr.Skipped,
					Output:  bytes.Clone(hr.Output),
					Err:     errVal,
				}
			}
		}
		notices := make([]Notice, len(cs.Notices))
		for j, n := range cs.Notices {
			notices[j] = Notice{Type: n.Type, Paths: slices.Clone(n.Paths)}
		}
		out[i] = SequenceStepOutcome{
			Position:       cs.Position,
			Kind:           cs.Kind,
			SourceID:       cs.SourceID,
			Disposition:    cs.Disposition,
			ResultCommitID: cs.ResultCommitID,
			ResultTreeID:   cs.ResultTreeID,
			Label:          cs.Label,
			Ref:            cs.Ref,
			HistoryMessage: cs.HistoryMessage,
			Settlements:    cloneSettlements(cs.Settlements),
			Notices:        notices,
			HookReports:    hrs,
		}
	}
	return out
}

func snapshotCommitID(c object.Commit) object.ID {
	if c == nil {
		return object.ID{}
	}
	return c.ID()
}

func snapshotTreeID(t object.Tree) object.ID {
	if t == nil {
		return object.ID{}
	}
	return t.ID()
}

func snapshotActor(a *Actor) *Actor {
	if a == nil {
		return nil
	}
	cp := *a
	if a.When != nil {
		w := *a.When
		cp.When = &w
	}
	return &cp
}

func snapshotInstruction(ins Instruction) InstructionSnapshot {
	var targets []TargetSnapshot
	if len(ins.MergeTargets) > 0 {
		targets = make([]TargetSnapshot, len(ins.MergeTargets))
		for i, mt := range ins.MergeTargets {
			targets[i] = TargetSnapshot{
				Label:    mt.Label,
				CommitID: snapshotCommitID(mt.Commit),
			}
		}
	}
	return InstructionSnapshot{
		Kind:            ins.Kind,
		CommitID:        snapshotCommitID(ins.Commit),
		Subject:         ins.Subject,
		OriginallyEmpty: ins.OriginallyEmpty,
		Message:         bytes.Clone(ins.Message),
		FixupFlag:       ins.FixupFlag,
		Command:         bytes.Clone(ins.Command),
		Label:           ins.Label,
		NewRoot:         ins.NewRoot,
		MergeFlag:       ins.MergeFlag,
		MergeTargets:    targets,
		Ref:             ins.Ref,
		MailStepIndex:   ins.MailStepIndex,
		RawLine:         bytes.Clone(ins.RawLine),
	}
}

func snapshotSequenceOptions(opts SequenceOptions) SequenceOptionsSnapshot {
	stratName := ""
	if opts.Strategy != nil {
		stratName = opts.Strategy.Name()
	}
	var baseIDs []object.ID
	if len(opts.Merge.Bases) > 0 {
		baseIDs = make([]object.ID, 0, len(opts.Merge.Bases))
		for _, b := range opts.Merge.Bases {
			if b != nil {
				baseIDs = append(baseIDs, b.ID())
			}
		}
	}
	algName := ""
	if opts.Merge.Tree.Content.Algorithm != nil {
		algName = lines.AlgorithmName(opts.Merge.Tree.Content.Algorithm)
	}
	wsFlags, _ := lines.WhitespaceFlagsOf(opts.Merge.Tree.Content.Identity)
	ovAlgName := ""
	if opts.Merge.StrategyOverrides.Algorithm != nil {
		ovAlgName = lines.AlgorithmName(opts.Merge.StrategyOverrides.Algorithm)
	}
	return SequenceOptionsSnapshot{
		Mainline:                  opts.Mainline,
		AllowReuse:                opts.AllowReuse,
		ForceRebase:               opts.ForceRebase,
		KeepInitialEmpty:          opts.KeepInitialEmpty,
		AllowEmpty:                opts.AllowEmpty,
		KeepRedundantCommits:      opts.KeepRedundantCommits,
		EmptyResult:               opts.EmptyResult,
		RescheduleFailedExec:      opts.RescheduleFailedExec,
		MissingPolicy:             opts.MissingPolicy,
		StrategyName:              stratName,
		BaseAbbrevLen:             opts.Merge.BaseAbbrevLen,
		BaseAbbrevByID:            maps.Clone(opts.Merge.BaseAbbrevByID),
		BaseIDs:                   baseIDs,
		DetectRenames:             opts.Merge.Tree.DetectRenames,
		SimilarityMinimum:         opts.Merge.Tree.SimilarityMinimum,
		BasenameFactor:            opts.Merge.Tree.BasenameFactor,
		RenameLimit:               opts.Merge.Tree.RenameLimit,
		DirectoryRenames:          opts.Merge.Tree.DirectoryRenames,
		MaterializeConflicts:      opts.Merge.Tree.MaterializeConflicts,
		Renormalize:               opts.Merge.Tree.Renormalize,
		BaseLabel:                 opts.Merge.Tree.BaseLabel,
		OursLabel:                 opts.Merge.Tree.OursLabel,
		TheirsLabel:               opts.Merge.Tree.TheirsLabel,
		SubtreeAuto:               opts.Merge.Tree.SubtreeAuto,
		SubtreePrefix:             opts.Merge.Tree.SubtreePrefix,
		AlgorithmName:             algName,
		WhitespaceFlags:           wsFlags,
		IndentHeuristic:           opts.Merge.Tree.Content.IndentHeuristic,
		ContentProfile:            opts.Merge.Tree.Content.Profile,
		Classification:            opts.Merge.Tree.Content.Classification,
		MaxInputSize:              opts.Merge.Tree.Content.MaxInputSize,
		ConflictStyle:             opts.Merge.Tree.Content.Style,
		MarkerSize:                opts.Merge.Tree.Content.MarkerSize,
		Favor:                     opts.Merge.Tree.Content.Favor,
		MaxResultSize:             opts.Merge.Tree.Content.MaxResultSize,
		OverrideFavor:             opts.Merge.StrategyOverrides.Favor,
		OverrideWhitespace:        opts.Merge.StrategyOverrides.Whitespace,
		OverrideRenormalize:       opts.Merge.StrategyOverrides.Renormalize,
		OverrideRenames:           opts.Merge.StrategyOverrides.Renames,
		OverrideRenameScore:       opts.Merge.StrategyOverrides.RenameScore,
		OverrideSubtree:           opts.Merge.StrategyOverrides.Subtree,
		OverrideSubtreePrefix:     opts.Merge.StrategyOverrides.SubtreePrefix,
		OverrideAlgorithmName:     ovAlgName,
		Author:                    snapshotActor(opts.Prepare.Author),
		Committer:                 snapshotActor(opts.Prepare.Committer),
		Message:                   bytes.Clone(opts.Prepare.Message),
		Provenance:                opts.Prepare.Provenance,
		CleanupMode:               opts.Prepare.CleanupMode,
		CommentPrefix:             opts.Prepare.CommentPrefix,
		Signoff:                   opts.Prepare.Signoff,
		RecordOrigin:              opts.Prepare.RecordOrigin,
		IgnoreDate:                opts.Prepare.IgnoreDate,
		CommitterDateIsAuthorDate: opts.Prepare.CommitterDateIsAuthorDate,
		AllowEmptyMessage:         opts.Prepare.AllowEmptyMessage,
		Encoding:                  opts.Prepare.Encoding,
		RepairUTF8:                opts.Prepare.RepairUTF8,
		ExtraHeaders:              slices.Clone(opts.Prepare.ExtraHeaders),
		ActionOverride:            opts.Prepare.ActionOverride,
		HistoryMessage:            opts.Prepare.HistoryMessage,
		HistoryMode:               opts.HistoryMode,
		HistoryActor:              snapshotActor(opts.HistoryActor),
	}
}

func algorithmFromName(name string) (lines.Algorithm, bool) {
	switch name {
	case "":
		return nil, true
	case "myers", "default":
		return lines.Myers(), true
	case "minimal":
		return lines.Minimal(), true
	case "patience":
		return lines.Patience(), true
	case "histogram":
		return lines.Histogram(), true
	default:
		return nil, false
	}
}

func strategyFromName(name string) Strategy {
	switch name {
	case "", StrategyNameOrt:
		return OrtStrategy(StrategyNameOrt)
	case StrategyNameRecursive:
		return OrtStrategy(StrategyNameRecursive)
	case StrategyNameSubtree:
		return SubtreeStrategy()
	case StrategyNameResolve:
		return ResolveStrategy()
	case StrategyNameOurs:
		return OursStrategy()
	case StrategyNameOctopus:
		return OctopusStrategy()
	default:
		return nil
	}
}

// Snapshot exports r into a pure value [SequenceSnapshot] containing defensive
// copies of all instructions, outcomes, bindings, conflicts, and generated
// objects (including any synthetic onto tree/commit).
func (r *SequenceResume) Snapshot() SequenceSnapshot {
	if r == nil {
		return SequenceSnapshot{}
	}
	insSnaps := make([]InstructionSnapshot, len(r.instructions))
	for i, ins := range r.instructions {
		insSnaps[i] = snapshotInstruction(ins)
	}
	var pendingSnap *InstructionSnapshot
	if r.pendingStep != nil {
		ps := snapshotInstruction(*r.pendingStep)
		pendingSnap = &ps
	}

	var labels map[string]object.ID
	if len(r.labels) > 0 {
		labels = make(map[string]object.ID, len(r.labels))
		for k, c := range r.labels {
			if c != nil {
				labels[k] = c.ID()
			}
		}
	}
	var combined *CombinedChainSnapshot
	if r.combined != nil {
		baseIDs := make([]object.ID, 0, len(r.combined.baseParents))
		for _, bp := range r.combined.baseParents {
			if bp != nil {
				baseIDs = append(baseIDs, bp.ID())
			}
		}
		ents := make([]SquashTemplateEntry, len(r.combined.entries))
		for i, e := range r.combined.entries {
			ents[i] = e
			ents[i].Message = bytes.Clone(e.Message)
		}
		combined = &CombinedChainSnapshot{
			BaseParentIDs: baseIDs,
			FirstAuthor:   r.combined.firstAuthor,
			OriginalIDs:   slices.Clone(r.combined.originalIDs),
			Entries:       ents,
			ActiveMessage: bytes.Clone(r.combined.activeMessage),
			LastCommitID:  snapshotCommitID(r.combined.lastCommit),
			CreatedIdx:    r.combined.createdIdx,
		}
	}
	var createdIDs []object.ID
	if len(r.createdCommits) > 0 {
		createdIDs = make([]object.ID, 0, len(r.createdCommits))
		for _, cc := range r.createdCommits {
			if cc != nil {
				createdIDs = append(createdIDs, cc.ID())
			}
		}
	}

	var branch *ResolvedRefBinding
	if r.branchBinding != nil {
		branch = &ResolvedRefBinding{
			Ref:         r.branchBinding.Ref,
			Expectation: r.branchResolvedExp,
		}
	}
	var origHead *ResolvedRefBinding
	if r.origHeadBinding != nil {
		origHead = &ResolvedRefBinding{
			Ref:         r.origHeadBinding.Ref,
			Expectation: r.origHeadResolvedExp,
		}
	}

	genMap := make(map[object.ID]object.Object, len(r.generatedObjects)+2)
	for id, g := range r.generatedObjects {
		if g != nil {
			genMap[id] = g
		}
	}
	if r.syntheticOntoTree != nil {
		genMap[r.syntheticOntoTree.ID()] = r.syntheticOntoTree
	}
	if r.syntheticOntoCommit != nil {
		genMap[r.syntheticOntoCommit.ID()] = r.syntheticOntoCommit
	}
	var genSnaps []GeneratedObjectSnapshot
	if len(genMap) > 0 {
		genIDs := make([]object.ID, 0, len(genMap))
		for id := range genMap {
			genIDs = append(genIDs, id)
		}
		object.SortIDs(genIDs)
		genSnaps = make([]GeneratedObjectSnapshot, 0, len(genIDs))
		for _, id := range genIDs {
			g := genMap[id]
			raw, err := object.ReadAll(context.Background(), g)
			if err == nil {
				genSnaps = append(genSnaps, GeneratedObjectSnapshot{
					ID:   id,
					Kind: g.Kind(),
					Data: bytes.Clone(raw),
				})
			}
		}
	}

	return SequenceSnapshot{
		Format:                r.format,
		Kind:                  r.kind,
		Instructions:          insSnaps,
		Cursor:                r.cursor,
		CurrentTipID:          snapshotCommitID(r.currentTip),
		PreStepTipID:          snapshotCommitID(r.preStepTip),
		OntoID:                snapshotCommitID(r.onto),
		SyntheticOntoCommitID: snapshotCommitID(r.syntheticOntoCommit),
		SyntheticOntoTreeID:   snapshotTreeID(r.syntheticOntoTree),
		OriginalTipID:         r.originalTipID,
		StopReason:            r.stopReason,
		PendingStep:           pendingSnap,
		PendingMessage:        bytes.Clone(r.pendingMessage),
		PendingAuthor:         r.pendingAuthor,
		PendingTreeID:         snapshotTreeID(r.pendingTree),
		PendingConflicts:      cloneConflicts(r.pendingConflicts),
		PendingCreatedCommit:  r.pendingCreatedCommit,
		Labels:                labels,
		Combined:              combined,
		CompletedSteps:        snapshotStepOutcomes(r.completedSteps),
		CreatedCommitIDs:      createdIDs,
		Replacements:          slices.Clone(r.replacements),
		UpdateRefIntents:      r.UpdateRefIntents(),
		Branch:                branch,
		OrigHead:              origHead,
		Options:               snapshotSequenceOptions(r.options),
		GeneratedObjects:      genSnaps,
		BorrowedDependencyIDs: slices.Clone(r.borrowedIDs),
		PersistedObjects:      slices.Clone(r.persistedObjects),
		LastHistoryMessage:    r.lastHistoryMessage,
	}
}

func checkOptionalIDFormat(expected object.Format, id object.ID) error {
	if !id.IsSet() {
		return nil
	}
	if !id.Format().Valid() {
		return &object.InvalidIDError{Format: id.Format()}
	}
	if id.Format() != expected {
		return &object.FormatMismatchError{Expected: expected, Actual: id.Format(), ID: id}
	}
	return nil
}

func checkExpectationFormat(expected object.Format, exp reference.Expectation) error {
	if exp.Kind() == reference.ExpectDirect {
		return checkOptionalIDFormat(expected, exp.ID())
	}
	return nil
}

// SequenceRuntime supplies non-serializable runtime callbacks and capability
// hooks when rehydrating a [SequenceSnapshot] via [RehydrateSequenceResume].
// All persisted scalar and value options come exclusively from `snap.Options`
// ([SequenceOptionsSnapshot]), avoiding dual-state overlap.
type SequenceRuntime struct {
	Strategy          Strategy
	DetectionPolicy   diff.DetectionPolicy
	DirectoryPolicy   DirectoryInferencePolicy
	Renormalizer      Renormalizer
	Submodules        SubmoduleResolver
	PathResolver      PathResolver
	Algorithm         lines.Algorithm
	OverrideAlgorithm lines.Algorithm
	Identity          lines.IdentityRule
	RegionPolicy      mergetext.RegionPolicy
	ContentResolver   mergetext.Resolver
	Presenter         mergetext.Presenter
	Drivers           *mergetext.DriverSet
	Selector          mergetext.DriverSelector
	Attributes        mergetext.AttributeResolver
	IdentityResolver  IdentityResolver
	Clock             object.Clock
	Cleanup           MessageCleanup
	Signer            signature.Signer
	SignatureFormats  []signature.Format
	Hooks             CommitHooks
	ProgramPermission ProgramPermissionChecker
	Events            CommitEventSink
}

// RehydrateSequenceResume reconstructs an immutable, store-detached
// [*SequenceResume] from snap, objs, and optional runtime callbacks in runtime,
// resolving commit and tree IDs across snap.GeneratedObjects and objs so the
// returned resume value can be passed directly to [ContinueSequence],
// [SkipSequence], or [AbandonSequence].
func RehydrateSequenceResume(
	ctx context.Context,
	objs object.Reader,
	snap SequenceSnapshot,
	runtime SequenceRuntime,
) (*SequenceResume, error) {
	if ctx == nil {
		panic("merge: nil context.Context in RehydrateSequenceResume is misuse")
	}
	if objs == nil {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Objects",
			Reason:   "object.Reader must not be nil",
		}
	}
	if !snap.Format.Valid() {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Format",
			Reason:   "snapshot Format must be valid",
		}
	}
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() && f.Format() != snap.Format {
		return nil, &object.FormatMismatchError{Expected: snap.Format, Actual: f.Format()}
	}
	if !snap.Kind.Valid() {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Kind",
			Reason:   fmt.Sprintf("invalid SequenceKind %q", snap.Kind),
		}
	}
	if !isValidStoppedReason(snap.StopReason) {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    "StopReason",
			Reason:   "snapshot StopReason must be a non-zero stopped reason",
		}
	}
	if snap.Cursor < 0 || snap.Cursor > len(snap.Instructions) {
		return nil, &InvalidSequenceError{
			Position: snap.Cursor,
			Input:    "Cursor",
			Reason:   "snapshot Cursor out of bounds",
		}
	}

	// Validate all snapshot ID formats and generated object payloads upfront before ctx.Err()!
	for _, headerID := range []object.ID{
		snap.CurrentTipID,
		snap.PreStepTipID,
		snap.OntoID,
		snap.SyntheticOntoCommitID,
		snap.SyntheticOntoTreeID,
		snap.OriginalTipID,
		snap.PendingTreeID,
	} {
		if err := checkOptionalIDFormat(snap.Format, headerID); err != nil {
			return nil, err
		}
	}
	checkInsSnapFormat := func(ins InstructionSnapshot) error {
		if err := checkOptionalIDFormat(snap.Format, ins.CommitID); err != nil {
			return err
		}
		for _, mt := range ins.MergeTargets {
			if err := checkOptionalIDFormat(snap.Format, mt.CommitID); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ins := range snap.Instructions {
		if err := checkInsSnapFormat(ins); err != nil {
			return nil, err
		}
	}
	if snap.PendingStep != nil {
		if err := checkInsSnapFormat(*snap.PendingStep); err != nil {
			return nil, err
		}
	}
	for lbl, id := range snap.Labels {
		if !id.IsSet() || id.IsNull() {
			return nil, &InvalidSequenceError{
				Position: -1,
				Input:    "Labels",
				Reason:   fmt.Sprintf("label %q must carry a valid non-null commit ID", lbl),
			}
		}
		if err := checkOptionalIDFormat(snap.Format, id); err != nil {
			return nil, err
		}
	}
	if snap.Combined != nil {
		for _, id := range snap.Combined.BaseParentIDs {
			if err := checkOptionalIDFormat(snap.Format, id); err != nil {
				return nil, err
			}
		}
		for _, id := range snap.Combined.OriginalIDs {
			if err := checkOptionalIDFormat(snap.Format, id); err != nil {
				return nil, err
			}
		}
		if err := checkOptionalIDFormat(snap.Format, snap.Combined.LastCommitID); err != nil {
			return nil, err
		}
	}
	checkConflictFormat := func(c Conflict) error {
		for _, se := range []*StageEntry{c.Base, c.Ours, c.Theirs} {
			if se != nil {
				if err := checkOptionalIDFormat(snap.Format, se.ID); err != nil {
					return err
				}
			}
		}
		for _, id := range c.SubmoduleMergeCommits {
			if err := checkOptionalIDFormat(snap.Format, id); err != nil {
				return err
			}
		}
		return nil
	}
	for _, c := range snap.PendingConflicts {
		if err := checkConflictFormat(c); err != nil {
			return nil, err
		}
	}
	for _, cs := range snap.CompletedSteps {
		for _, id := range []object.ID{cs.SourceID, cs.ResultCommitID, cs.ResultTreeID} {
			if err := checkOptionalIDFormat(snap.Format, id); err != nil {
				return nil, err
			}
		}
		for _, st := range cs.Settlements {
			for _, c := range st.Conflicts {
				if err := checkConflictFormat(c); err != nil {
					return nil, err
				}
			}
			for _, asgn := range st.Assignments {
				if err := checkOptionalIDFormat(snap.Format, asgn.ID); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, id := range snap.CreatedCommitIDs {
		if err := checkOptionalIDFormat(snap.Format, id); err != nil {
			return nil, err
		}
	}
	for _, r := range snap.Replacements {
		for _, id := range []object.ID{r.OriginalID, r.ReplacementID, r.SurvivingTip, r.MatchingID} {
			if err := checkOptionalIDFormat(snap.Format, id); err != nil {
				return nil, err
			}
		}
	}
	for _, intent := range snap.UpdateRefIntents {
		if err := checkExpectationFormat(snap.Format, intent.Old); err != nil {
			return nil, err
		}
		if err := checkOptionalIDFormat(snap.Format, intent.NewID); err != nil {
			return nil, err
		}
	}
	if snap.Branch != nil {
		if err := checkExpectationFormat(snap.Format, snap.Branch.Expectation); err != nil {
			return nil, err
		}
	}
	if snap.OrigHead != nil {
		if err := checkExpectationFormat(snap.Format, snap.OrigHead.Expectation); err != nil {
			return nil, err
		}
	}
	for id := range snap.Options.BaseAbbrevByID {
		if err := checkOptionalIDFormat(snap.Format, id); err != nil {
			return nil, err
		}
	}
	for _, id := range snap.Options.BaseIDs {
		if err := checkOptionalIDFormat(snap.Format, id); err != nil {
			return nil, err
		}
	}
	for _, id := range snap.BorrowedDependencyIDs {
		if err := checkOptionalIDFormat(snap.Format, id); err != nil {
			return nil, err
		}
	}
	for _, po := range snap.PersistedObjects {
		if err := checkOptionalIDFormat(snap.Format, po.ID); err != nil {
			return nil, err
		}
	}

	alg, ok := algorithmFromName(snap.Options.AlgorithmName)
	if !ok {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Options.AlgorithmName",
			Reason:   fmt.Sprintf("unknown diff algorithm %q", snap.Options.AlgorithmName),
		}
	}
	ovAlg, ok := algorithmFromName(snap.Options.OverrideAlgorithmName)
	if !ok {
		return nil, &InvalidSequenceError{
			Position: -1,
			Input:    "Options.OverrideAlgorithmName",
			Reason:   fmt.Sprintf("unknown override diff algorithm %q", snap.Options.OverrideAlgorithmName),
		}
	}
	strat := runtime.Strategy
	if strat != nil {
		if snap.Options.StrategyName != "" && strat.Name() != snap.Options.StrategyName {
			return nil, &InvalidSequenceError{
				Position: -1,
				Input:    "Runtime.Strategy",
				Reason:   fmt.Sprintf("runtime Strategy %q does not match snapshot Options.StrategyName %q", strat.Name(), snap.Options.StrategyName),
			}
		}
	} else {
		strat = strategyFromName(snap.Options.StrategyName)
		if strat == nil {
			return nil, &InvalidSequenceError{
				Position: -1,
				Input:    "Options.StrategyName",
				Reason:   fmt.Sprintf("unknown or unrestored custom strategy %q", snap.Options.StrategyName),
			}
		}
	}

	genMap := make(map[object.ID]object.Object, len(snap.GeneratedObjects))
	overlay := newMemOverlayReader(snap.Format, objs)
	for i, g := range snap.GeneratedObjects {
		if !g.ID.IsSet() || g.ID.IsNull() {
			return nil, &InvalidSequenceError{
				Position: i,
				Input:    "GeneratedObjects",
				Reason:   "generated object ID must be set and non-null",
			}
		}
		if err := checkOptionalIDFormat(snap.Format, g.ID); err != nil {
			return nil, err
		}
		if !g.Kind.Valid() {
			return nil, &InvalidSequenceError{
				Position: i,
				Input:    "GeneratedObjects",
				Reason:   fmt.Sprintf("invalid generated object kind %d", uint8(g.Kind)),
			}
		}
		computed, hErr := object.ComputeID(context.Background(), snap.Format, g.Kind, object.NewBytesContent(g.Data))
		if hErr != nil {
			return nil, hErr
		}
		if computed != g.ID {
			return nil, &object.CorruptError{
				ID:     g.ID,
				Detail: fmt.Sprintf("generated object payload hashes to %s", computed),
			}
		}
		lazyObj, lErr := object.NewLazyObject(g.ID, g.Kind, object.NewBytesContent(bytes.Clone(g.Data)), nil)
		if lErr != nil {
			return nil, lErr
		}
		stored := overlay.put(lazyObj)
		genMap[g.ID] = stored
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	resolveCommit := func(id object.ID) (object.Commit, error) {
		if !id.IsSet() || id.IsNull() {
			return nil, nil
		}
		obj, err := overlay.Object(ctx, id)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if obj.Kind() != object.KindCommit {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       id,
				Expected: object.KindCommit,
				Actual:   obj.Kind(),
			}
		}
		c, ok := obj.(object.Commit)
		if !ok {
			upgraded, uErr := object.NewLazyObject(id, object.KindCommit, obj, overlay)
			if uErr != nil {
				return nil, uErr
			}
			c = upgraded.(object.Commit)
		}
		if b, bOK := object.BindReader(c, overlay).(object.Commit); bOK {
			c = b
		}
		return c, nil
	}

	resolveTree := func(id object.ID) (object.Tree, error) {
		if !id.IsSet() || id.IsNull() {
			return nil, nil
		}
		obj, err := overlay.Object(ctx, id)
		if err != nil {
			return nil, object.AttachSourceErrorID(id, err)
		}
		if obj.Kind() != object.KindTree {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       id,
				Expected: object.KindTree,
				Actual:   obj.Kind(),
			}
		}
		tr, ok := obj.(object.Tree)
		if !ok {
			upgraded, uErr := object.NewLazyObject(id, object.KindTree, obj, overlay)
			if uErr != nil {
				return nil, uErr
			}
			tr = upgraded.(object.Tree)
		}
		if b, bOK := object.BindReader(tr, overlay).(object.Tree); bOK {
			tr = b
		}
		return tr, nil
	}

	rehydrateIns := func(ins InstructionSnapshot) (Instruction, error) {
		var c object.Commit
		if ins.CommitID.IsSet() && !ins.CommitID.IsNull() {
			var err error
			c, err = resolveCommit(ins.CommitID)
			if err != nil {
				return Instruction{}, err
			}
		}
		var targets []Target
		if len(ins.MergeTargets) > 0 {
			targets = make([]Target, len(ins.MergeTargets))
			for i, mt := range ins.MergeTargets {
				var mtCommit object.Commit
				if mt.CommitID.IsSet() && !mt.CommitID.IsNull() {
					var err error
					mtCommit, err = resolveCommit(mt.CommitID)
					if err != nil {
						return Instruction{}, err
					}
				}
				targets[i] = Target{
					Label:  mt.Label,
					Commit: mtCommit,
				}
			}
		}
		return Instruction{
			Kind:            ins.Kind,
			Commit:          c,
			Subject:         ins.Subject,
			OriginallyEmpty: ins.OriginallyEmpty,
			Message:         bytes.Clone(ins.Message),
			FixupFlag:       ins.FixupFlag,
			Command:         bytes.Clone(ins.Command),
			Label:           ins.Label,
			NewRoot:         ins.NewRoot,
			MergeFlag:       ins.MergeFlag,
			MergeTargets:    targets,
			Ref:             ins.Ref,
			MailStepIndex:   ins.MailStepIndex,
			RawLine:         bytes.Clone(ins.RawLine),
		}, nil
	}

	instructions := make([]Instruction, len(snap.Instructions))
	for i, ins := range snap.Instructions {
		rehydrated, err := rehydrateIns(ins)
		if err != nil {
			return nil, err
		}
		instructions[i] = rehydrated
	}

	var pendingStep *Instruction
	if snap.PendingStep != nil {
		rehydrated, err := rehydrateIns(*snap.PendingStep)
		if err != nil {
			return nil, err
		}
		pendingStep = &rehydrated
	}

	curTip, err := resolveCommit(snap.CurrentTipID)
	if err != nil {
		return nil, err
	}
	preTip, err := resolveCommit(snap.PreStepTipID)
	if err != nil {
		return nil, err
	}
	onto, err := resolveCommit(snap.OntoID)
	if err != nil {
		return nil, err
	}
	synthCommit, err := resolveCommit(snap.SyntheticOntoCommitID)
	if err != nil {
		return nil, err
	}
	synthTree, err := resolveTree(snap.SyntheticOntoTreeID)
	if err != nil {
		return nil, err
	}
	pendTree, err := resolveTree(snap.PendingTreeID)
	if err != nil {
		return nil, err
	}

	// Always initialize non-nil maps so subsequent InstLabel / InstUpdateRef steps never panic!
	labels := make(map[string]object.Commit, len(snap.Labels))
	for k, id := range snap.Labels {
		lc, lErr := resolveCommit(id)
		if lErr != nil {
			return nil, lErr
		}
		labels[k] = lc
	}

	var combined *combinedChainState
	if snap.Combined != nil {
		baseParents := make([]object.Commit, 0, len(snap.Combined.BaseParentIDs))
		for _, id := range snap.Combined.BaseParentIDs {
			bp, bErr := resolveCommit(id)
			if bErr != nil {
				return nil, bErr
			}
			if bp != nil {
				baseParents = append(baseParents, bp)
			}
		}
		lastC, lErr := resolveCommit(snap.Combined.LastCommitID)
		if lErr != nil {
			return nil, lErr
		}
		ents := make([]SquashTemplateEntry, len(snap.Combined.Entries))
		for i, e := range snap.Combined.Entries {
			ents[i] = e
			ents[i].Message = bytes.Clone(e.Message)
		}
		combined = &combinedChainState{
			baseParents:   baseParents,
			firstAuthor:   snap.Combined.FirstAuthor,
			originalIDs:   slices.Clone(snap.Combined.OriginalIDs),
			entries:       ents,
			activeMessage: bytes.Clone(snap.Combined.ActiveMessage),
			lastCommit:    lastC,
			createdIdx:    snap.Combined.CreatedIdx,
		}
	}

	var createdCommits []object.Commit
	if len(snap.CreatedCommitIDs) > 0 {
		createdCommits = make([]object.Commit, 0, len(snap.CreatedCommitIDs))
		for _, id := range snap.CreatedCommitIDs {
			cc, cErr := resolveCommit(id)
			if cErr != nil {
				return nil, cErr
			}
			if cc != nil {
				createdCommits = append(createdCommits, cc)
			}
		}
	}

	updateRefs := make(map[reference.Name]SequenceRefIntent, len(snap.UpdateRefIntents))
	var updateRefOrder []reference.Name
	if len(snap.UpdateRefIntents) > 0 {
		updateRefOrder = make([]reference.Name, 0, len(snap.UpdateRefIntents))
		for _, intent := range snap.UpdateRefIntents {
			if _, exists := updateRefs[intent.Ref]; !exists {
				updateRefOrder = append(updateRefOrder, intent.Ref)
			}
			updateRefs[intent.Ref] = intent
		}
	}

	var resolvedBases []object.Commit
	if len(snap.Options.BaseIDs) > 0 {
		resolvedBases = make([]object.Commit, 0, len(snap.Options.BaseIDs))
		for _, id := range snap.Options.BaseIDs {
			bc, bErr := resolveCommit(id)
			if bErr != nil {
				return nil, bErr
			}
			if bc != nil {
				resolvedBases = append(resolvedBases, bc)
			}
		}
	}

	effAlg := runtime.Algorithm
	if effAlg == nil {
		effAlg = alg
	}
	effIdent := runtime.Identity
	if effIdent == nil && snap.Options.WhitespaceFlags != lines.WhitespaceNone {
		effIdent = lines.WhitespaceIdentity(snap.Options.WhitespaceFlags)
	}
	effOvAlg := runtime.OverrideAlgorithm
	if effOvAlg == nil {
		effOvAlg = ovAlg
	}

	rehydratedOpts := SequenceOptions{
		Mainline:             snap.Options.Mainline,
		AllowReuse:           snap.Options.AllowReuse,
		ForceRebase:          snap.Options.ForceRebase,
		KeepInitialEmpty:     snap.Options.KeepInitialEmpty,
		AllowEmpty:           snap.Options.AllowEmpty,
		KeepRedundantCommits: snap.Options.KeepRedundantCommits,
		EmptyResult:          snap.Options.EmptyResult,
		RescheduleFailedExec: snap.Options.RescheduleFailedExec,
		MissingPolicy:        snap.Options.MissingPolicy,
		Strategy:             strat,
		Merge: CommitMergeOptions{
			BaseAbbrevLen:  snap.Options.BaseAbbrevLen,
			BaseAbbrevByID: maps.Clone(snap.Options.BaseAbbrevByID),
			Bases:          resolvedBases,
			Tree: TreeOptions{
				DetectRenames:        snap.Options.DetectRenames,
				SimilarityMinimum:    snap.Options.SimilarityMinimum,
				BasenameFactor:       snap.Options.BasenameFactor,
				RenameLimit:          snap.Options.RenameLimit,
				DirectoryRenames:     snap.Options.DirectoryRenames,
				DetectionPolicy:      runtime.DetectionPolicy,
				DirectoryPolicy:      runtime.DirectoryPolicy,
				MaterializeConflicts: snap.Options.MaterializeConflicts,
				Renormalize:          snap.Options.Renormalize,
				Renormalizer:         runtime.Renormalizer,
				Submodules:           runtime.Submodules,
				Resolver:             runtime.PathResolver,
				BaseLabel:            snap.Options.BaseLabel,
				OursLabel:            snap.Options.OursLabel,
				TheirsLabel:          snap.Options.TheirsLabel,
				SubtreeAuto:          snap.Options.SubtreeAuto,
				SubtreePrefix:        snap.Options.SubtreePrefix,
				Content: mergetext.Options{
					Algorithm:       effAlg,
					Identity:        effIdent,
					IndentHeuristic: snap.Options.IndentHeuristic,
					Profile:         snap.Options.ContentProfile,
					Classification:  snap.Options.Classification,
					MaxInputSize:    snap.Options.MaxInputSize,
					Style:           snap.Options.ConflictStyle,
					MarkerSize:      snap.Options.MarkerSize,
					Favor:           snap.Options.Favor,
					RegionPolicy:    runtime.RegionPolicy,
					Resolver:        runtime.ContentResolver,
					Presenter:       runtime.Presenter,
					Drivers:         runtime.Drivers,
					Selector:        runtime.Selector,
					Attributes:      runtime.Attributes,
					MaxResultSize:   snap.Options.MaxResultSize,
				},
			},
			StrategyOverrides: TreeStrategyOverrides{
				Favor:         snap.Options.OverrideFavor,
				Whitespace:    snap.Options.OverrideWhitespace,
				Renormalize:   snap.Options.OverrideRenormalize,
				Renames:       snap.Options.OverrideRenames,
				RenameScore:   snap.Options.OverrideRenameScore,
				Subtree:       snap.Options.OverrideSubtree,
				SubtreePrefix: snap.Options.OverrideSubtreePrefix,
				Algorithm:     effOvAlg,
			},
		},
		Prepare: ReplayCommitOptions{
			Author:                    snapshotActor(snap.Options.Author),
			Committer:                 snapshotActor(snap.Options.Committer),
			IdentityResolver:          runtime.IdentityResolver,
			Clock:                     runtime.Clock,
			Message:                   bytes.Clone(snap.Options.Message),
			Provenance:                snap.Options.Provenance,
			Cleanup:                   runtime.Cleanup,
			CleanupMode:               snap.Options.CleanupMode,
			CommentPrefix:             snap.Options.CommentPrefix,
			Signoff:                   snap.Options.Signoff,
			RecordOrigin:              snap.Options.RecordOrigin,
			IgnoreDate:                snap.Options.IgnoreDate,
			CommitterDateIsAuthorDate: snap.Options.CommitterDateIsAuthorDate,
			AllowEmptyMessage:         snap.Options.AllowEmptyMessage,
			Encoding:                  snap.Options.Encoding,
			RepairUTF8:                snap.Options.RepairUTF8,
			ExtraHeaders:              slices.Clone(snap.Options.ExtraHeaders),
			Signer:                    runtime.Signer,
			SignatureFormats:          slices.Clone(runtime.SignatureFormats),
			Hooks:                     runtime.Hooks,
			ProgramPermission:         runtime.ProgramPermission,
			Events:                    runtime.Events,
			ActionOverride:            snap.Options.ActionOverride,
			HistoryMessage:            snap.Options.HistoryMessage,
		},
		HistoryMode:  snap.Options.HistoryMode,
		HistoryActor: snapshotActor(snap.Options.HistoryActor),
	}

	var branchBind *SequenceRefBinding
	var branchExp reference.Expectation
	if snap.Branch != nil {
		exp := snap.Branch.Expectation
		branchBind = &SequenceRefBinding{Ref: snap.Branch.Ref, Expectation: &exp}
		branchExp = exp
	}
	var origHeadBind *SequenceRefBinding
	var origHeadExp reference.Expectation
	if snap.OrigHead != nil {
		exp := snap.OrigHead.Expectation
		origHeadBind = &SequenceRefBinding{Ref: snap.OrigHead.Ref, Expectation: &exp}
		origHeadExp = exp
	}

	resumed := &SequenceResume{
		format:               snap.Format,
		kind:                 snap.Kind,
		instructions:         instructions,
		cursor:               snap.Cursor,
		currentTip:           curTip,
		preStepTip:           preTip,
		onto:                 onto,
		syntheticOntoCommit:  synthCommit,
		syntheticOntoTree:    synthTree,
		originalTipID:        snap.OriginalTipID,
		stopReason:           snap.StopReason,
		pendingStep:          pendingStep,
		pendingMessage:       bytes.Clone(snap.PendingMessage),
		pendingAuthor:        snap.PendingAuthor,
		pendingTree:          pendTree,
		pendingConflicts:     cloneConflicts(snap.PendingConflicts),
		pendingCreatedCommit: snap.PendingCreatedCommit,
		labels:               labels,
		combined:             combined,
		completedSteps:       rehydrateStepOutcomes(snap.CompletedSteps),
		createdCommits:       createdCommits,
		replacements:         slices.Clone(snap.Replacements),
		updateRefs:           updateRefs,
		updateRefOrder:       updateRefOrder,
		branchBinding:        branchBind,
		branchResolvedExp:    branchExp,
		origHeadBinding:      origHeadBind,
		origHeadResolvedExp:  origHeadExp,
		options:              rehydratedOpts,
		generatedObjects:     genMap,
		borrowedIDs:          slices.Clone(snap.BorrowedDependencyIDs),
		persistedObjects:     slices.Clone(snap.PersistedObjects),
		lastHistoryMessage:   snap.LastHistoryMessage,
	}
	resumed.detachFromStores()
	return resumed, nil
}

func isValidStoppedReason(r SequenceStopReason) bool {
	switch r {
	case StopConflict, StopEdit, StopBreak, StopEmpty, StopExecFailed, StopAM:
		return true
	default:
		return false
	}
}
