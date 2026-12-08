package transport

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
)

func resolvePackPublisher(explicit pack.IndexedPackPublisher, persister object.Persister) pack.IndexedPackPublisher {
	if explicit != nil {
		if fn, ok := explicit.(pack.IndexedPackPublisherFunc); !ok || fn != nil {
			return explicit
		}
	}
	if persister == nil {
		return nil
	}
	if tp, ok := object.UnwrapAs[pack.IndexedPackPublisher](persister); ok {
		return tp
	}
	return nil
}

func resolvePackStreamPublisher(explicit pack.IndexedPackPublisher, persister object.Persister) pack.PackStreamPublisher {
	if explicit != nil {
		if fn, ok := explicit.(pack.IndexedPackPublisherFunc); !ok || fn != nil {
			if sp, sOK := explicit.(pack.PackStreamPublisher); sOK {
				if sfn, isFn := sp.(pack.PackStreamPublisherFunc); !isFn || sfn != nil {
					return sp
				}
			}
			return nil
		}
	}
	if persister == nil {
		return nil
	}
	if sp, ok := object.UnwrapAs[pack.PackStreamPublisher](persister); ok {
		return sp
	}
	return nil
}

// QuarantineStore is the minimal private staging capability required by a
// caller-supplied [QuarantineSession].
type QuarantineStore interface {
	object.Reader
	object.Persister
}

// QuarantineCleanupFunc releases a caller-opened [QuarantineSession]. A nil
// function is a safe no-op.
type QuarantineCleanupFunc func() error

// Cleanup invokes f(), returning nil when f is nil.
func (f QuarantineCleanupFunc) Cleanup() error {
	if f == nil {
		return nil
	}
	return f()
}

// QuarantineSession represents a caller-opened private staging store for one
// [ServeReceivePack] call (optional; when omitted, [ServeReceivePack] uses an
// in-memory indexed-pack quarantine isolated from repository storage).
//
// Callers may supply disk-backed Backing and FixedThinDest (such as temporary
// *os.File handles) without Store to stage and stream-publish multi-gigabyte
// pushes with bounded memory.
type QuarantineSession struct {
	Store         QuarantineStore
	Backing       pack.BackingStorage
	FixedThinDest pack.RandomAccessStorage
	Discard       QuarantineCleanupFunc
}

// QuarantineOpener opens a fresh private [QuarantineSession] for one push.
type QuarantineOpener interface {
	OpenQuarantine(ctx context.Context, format object.Format) (QuarantineSession, error)
}

// QuarantineOpenerFunc adapts a plain function to [QuarantineOpener].
type QuarantineOpenerFunc func(ctx context.Context, format object.Format) (QuarantineSession, error)

// OpenQuarantine invokes f(ctx, format), failing with [*ServingFunctionFailedError] when f is nil.
func (f QuarantineOpenerFunc) OpenQuarantine(ctx context.Context, format object.Format) (QuarantineSession, error) {
	if ctx == nil {
		panic("transport: nil context.Context in QuarantineOpenerFunc.OpenQuarantine is misuse")
	}
	if f == nil {
		return QuarantineSession{}, &ServingFunctionFailedError{
			Service: ServiceReceivePack,
			Phase:   "quarantine",
			Role:    "QuarantineOpener",
			Reason:  "nil QuarantineOpenerFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return QuarantineSession{}, err
	}
	return f(ctx, format)
}

type quarantineCompositeReader struct {
	format object.Format
	stage  object.Reader
	base   object.Reader
	closed *atomic.Bool
}

func (r *quarantineCompositeReader) Format() object.Format {
	return r.format
}

func (r *quarantineCompositeReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if ctx == nil {
		panic("transport: nil context.Context in quarantineCompositeReader.Object is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.closed != nil && r.closed.Load() {
		return nil, &object.StaleError{Detail: "quarantine composite reader is closed after verdict completion"}
	}
	if r.stage != nil {
		obj, sErr := r.stage.Object(ctx, id)
		if sErr == nil {
			return object.NewLazyObject(obj.ID(), obj.Kind(), obj, r)
		}
		if !errors.Is(sErr, object.ErrNotFound) {
			return nil, sErr
		}
	}
	obj, bErr := r.base.Object(ctx, id)
	if bErr != nil {
		return nil, bErr
	}
	return object.NewLazyObject(obj.ID(), obj.Kind(), obj, r)
}

func (r *quarantineCompositeReader) MemberReaders() []object.Reader {
	if r == nil || (r.closed != nil && r.closed.Load()) {
		return nil
	}
	if r.stage != nil {
		return []object.Reader{r.stage, r.base}
	}
	if r.base != nil {
		return []object.Reader{r.base}
	}
	return nil
}

func (r *quarantineCompositeReader) InterceptedCapabilities() []any {
	if r == nil || (r.closed != nil && r.closed.Load()) || r.base == nil {
		return nil
	}
	if ga, ok := object.UnwrapAs[revision.GraphAccelerator](r.base); ok {
		return []any{ga}
	}
	return nil
}

func (r *quarantineCompositeReader) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if ctx == nil {
		panic("transport: nil context.Context in quarantineCompositeReader.ResolvePrefix is misuse")
	}
	norm, err := object.AdmitResolvePrefix(ctx, r.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	if r.closed != nil && r.closed.Load() {
		return object.ID{}, &object.StaleError{Detail: "quarantine composite reader is closed after verdict completion"}
	}
	seen := make(map[object.ID]struct{})
	var candidates []object.ID
	addCandidate := func(id object.ID) {
		if !id.IsSet() || id.IsNull() {
			return
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			candidates = append(candidates, id)
		}
	}
	collectFrom := func(rd object.Reader) error {
		if rd == nil {
			return nil
		}
		if sba, ok := rd.(stagingBaseAdapter); ok && sba.reader == nil {
			return nil
		}
		if pr, ok := object.UnwrapAs[object.PrefixResolver](rd); ok && pr != nil {
			id, pErr := pr.ResolvePrefix(ctx, norm)
			if pErr == nil {
				addCandidate(id)
				return nil
			}
			var amb *object.AmbiguousPrefixError
			if errors.As(pErr, &amb) && amb != nil {
				for _, cid := range amb.Candidates {
					addCandidate(cid)
				}
				return nil
			}
			if errors.Is(pErr, object.ErrNotFound) {
				return nil
			}
			return pErr
		}
		if sc, ok := object.UnwrapAs[object.Scanner](rd); ok && sc != nil {
			return sc.Each(ctx, func(id object.ID) error {
				if cErr := ctx.Err(); cErr != nil {
					return cErr
				}
				if object.MatchesPrefix(id, norm) {
					addCandidate(id)
				}
				return nil
			})
		}
		if len(norm) == r.format.HexSize() {
			id, pErr := object.ParseID(r.format, norm)
			if pErr == nil && !id.IsNull() {
				if chk, ok := object.UnwrapAs[object.Checker](rd); ok && chk != nil {
					present, hErr := chk.Has(ctx, id)
					if hErr != nil {
						return hErr
					}
					if present {
						addCandidate(id)
					}
					return nil
				}
				_, oErr := rd.Object(ctx, id)
				if oErr == nil {
					addCandidate(id)
					return nil
				}
				if errors.Is(oErr, object.ErrNotFound) {
					return nil
				}
				return oErr
			}
			return nil
		}
		return &object.CapabilityUnavailableError{
			Capability: "object.PrefixResolver",
			Subject:    "quarantineCompositeReader",
		}
	}
	if err := collectFrom(r.stage); err != nil {
		return object.ID{}, err
	}
	if err := collectFrom(r.base); err != nil {
		return object.ID{}, err
	}
	switch len(candidates) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return candidates[0], nil
	default:
		object.SortIDs(candidates)
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: candidates}
	}
}

// NameCheckStage distinguishes checking a client's original wire reference name
// from checking the symbolically resolved destination name.
type NameCheckStage uint8

const (
	// NameCheckOriginal checks the client's original wire reference name before symbolic resolution.
	NameCheckOriginal NameCheckStage = 1
	// NameCheckResolved checks the resolved non-symbolic target reference name.
	NameCheckResolved NameCheckStage = 2
)

// String returns "original" or "resolved".
func (s NameCheckStage) String() string {
	switch s {
	case NameCheckOriginal:
		return "original"
	case NameCheckResolved:
		return "resolved"
	default:
		return fmt.Sprintf("NameCheckStage(%d)", s)
	}
}

// NameCheckRequest describes one reference name checked against [NamePolicy].
type NameCheckRequest struct {
	Stage   NameCheckStage
	Command PushCommand
	Name    reference.Name
}

// NamePolicy decides whether an original or resolved push reference name is
// permitted.
type NamePolicy interface {
	CheckRefName(ctx context.Context, req NameCheckRequest) error
}

// NamePolicyFunc adapts a plain function to [NamePolicy]. A nil function allows
// all wire-valid reference names.
type NamePolicyFunc func(ctx context.Context, req NameCheckRequest) error

// CheckRefName invokes f(ctx, req), returning nil when f is nil.
func (f NamePolicyFunc) CheckRefName(ctx context.Context, req NameCheckRequest) error {
	if ctx == nil {
		panic("transport: nil context.Context in NamePolicyFunc.CheckRefName is misuse")
	}
	if f == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, req)
}

// ResolvedPushCommand holds one client [PushCommand] together with its symbolic
// resolution chain, final resolved destination name, takeover selection state,
// and any command-local built-in refusal established prior to [PushVerdict].
type ResolvedPushCommand struct {
	Index            int
	Original         PushCommand
	ResolvedName     reference.Name
	HasResolved      bool
	Unborn           bool
	SymbolicChain    []reference.Name
	TakeoverSelected bool
	Refused          bool
	ClientReason     string
	RefusalCause     error
}

// CoalescedCommandGroup represents one or more [ResolvedPushCommand] entries
// that resolved to the same destination reference name with equal `(Old, New)`
// object IDs.
type CoalescedCommandGroup struct {
	GroupIndex       int
	ResolvedName     reference.Name
	Old              object.ID
	New              object.ID
	MemberIndices    []int
	TakeoverSelected bool
	Refused          bool
	ClientReason     string
	RefusalCause     error
}

// CreationBaselineResolver optionally supplies existing reference names whose
// view-clipped histories form the excluded baseline when computing per-command
// new objects for a creation (`Old.IsNull`) targeting resolvedRef.
type CreationBaselineResolver interface {
	ResolveCreationBaselines(resolvedRef reference.Name) []reference.Name
}

// CreationBaselineFunc adapts a plain function to [CreationBaselineResolver]. A
// nil function supplies no creation baseline references.
type CreationBaselineFunc func(resolvedRef reference.Name) []reference.Name

// ResolveCreationBaselines invokes f(resolvedRef), returning nil when f is nil.
func (f CreationBaselineFunc) ResolveCreationBaselines(resolvedRef reference.Name) []reference.Name {
	if f == nil {
		return nil
	}
	return f(resolvedRef)
}

// ArrivedEntrySummary records per-entry metadata from [pack.IngestResult]
// without inferring arrived objects from quarantine store contents.
type ArrivedEntrySummary struct {
	Index        uint32
	ID           object.ID
	Kind         object.Kind
	Offset       uint64
	EncodedBytes uint64
	Size         uint64
}

// PushObjectSets provides the three distinct object sets required by
// [PushVerdict] (`NewForGroup`, `RepositoryNew`, and `Arrived`) over the
// verdict-scoped quarantine composite reader.
type PushObjectSets struct {
	ArrivedIDs       []object.ID
	ArrivedEntries   []ArrivedEntrySummary
	ExternalBaseIDs  []object.ID
	ConsumedBytes    uint64
	newPerGroup      func(ctx context.Context, groupIndex int) ([]object.ID, error)
	newForRepository func(ctx context.Context) ([]object.ID, error)
}

// NewForGroup computes the exact positive reachable object set of groupIndex's
// `New` target minus its own view-clipped excluded closure (`Old` for updates,
// or the host-supplied creation baseline for creations), failing if required
// content is cut by an unexcused shallow or promised absence.
func (s PushObjectSets) NewForGroup(ctx context.Context, groupIndex int) ([]object.ID, error) {
	if ctx == nil {
		panic("transport: nil context.Context in PushObjectSets.NewForGroup is misuse")
	}
	if s.newPerGroup == nil {
		return nil, nil
	}
	return s.newPerGroup(ctx, groupIndex)
}

// RepositoryNew computes the objects reachable from all non-null `New` targets
// in the push that are not reachable from any pre-update reference in the
// repository reference snapshot.
func (s PushObjectSets) RepositoryNew(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("transport: nil context.Context in PushObjectSets.RepositoryNew is misuse")
	}
	if s.newForRepository == nil {
		return nil, nil
	}
	return s.newForRepository(ctx)
}

// PushVerdictRequest carries all inputs delivered once to [PushVerdict] before
// object publication.
type PushVerdictRequest struct {
	Format                object.Format
	Version               ProtocolVersion
	AuthenticatedUser     string
	PeerAddress           string
	RepositoryPath        string
	Atomic                bool
	PushOptionsNegotiated bool
	PushOptions           []string
	Commands              []ResolvedPushCommand
	Groups                []CoalescedCommandGroup
	Certificate           CertificateEvidence
	Objects               object.Reader
	Sets                  PushObjectSets
	Events                EventSink
	SendBand2             Band2WriterFunc
}

// GroupRejection records a per-group refusal returned by a [PushVerdict].
type GroupRejection struct {
	GroupIndex int
	Reason     string
	Cause      error
}

// PushVerdictResult expresses a [PushVerdict]'s decision: accept, whole-push
// refusal, or per-group refusals, plus any resolved reference names explicitly
// permitted for checked-out branch mutation via `warn` or `ignore`.
type PushVerdictResult struct {
	RejectWhole         bool
	WholeReason         string
	WholeCause          error
	GroupRejections     []GroupRejection
	AllowCheckedOutRefs []reference.Name
}

// PushVerdict evaluates host push policy once before object publication.
type PushVerdict interface {
	EvaluatePush(ctx context.Context, req PushVerdictRequest) (PushVerdictResult, error)
}

// PushVerdictFunc adapts a plain function to [PushVerdict]. A nil function
// accepts all commands.
type PushVerdictFunc func(ctx context.Context, req PushVerdictRequest) (PushVerdictResult, error)

// EvaluatePush invokes f(ctx, req), accepting when f is nil.
func (f PushVerdictFunc) EvaluatePush(ctx context.Context, req PushVerdictRequest) (PushVerdictResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in PushVerdictFunc.EvaluatePush is misuse")
	}
	if f == nil {
		return PushVerdictResult{}, nil
	}
	if err := ctx.Err(); err != nil {
		return PushVerdictResult{}, err
	}
	return f(ctx, req)
}

// ComposePushVerdicts composes zero or more [PushVerdict] instances in order,
// stopping immediately on a whole-push rejection or error and accumulating
// per-group rejections so already-refused groups are reflected in later
// verdicts' `Groups[i].Refused` input.
func ComposePushVerdicts(verdicts ...PushVerdict) PushVerdict {
	return PushVerdictFunc(func(ctx context.Context, req PushVerdictRequest) (PushVerdictResult, error) {
		curReq := req
		curReq.Commands = slices.Clone(req.Commands)
		curReq.Groups = slices.Clone(req.Groups)

		var combined PushVerdictResult
		rejectedGroups := make(map[int]bool)

		for _, v := range verdicts {
			if v == nil {
				continue
			}
			if fn, ok := v.(PushVerdictFunc); ok && fn == nil {
				continue
			}
			res, err := v.EvaluatePush(ctx, curReq)
			if err != nil {
				return combined, err
			}
			for _, r := range res.AllowCheckedOutRefs {
				if !slices.Contains(combined.AllowCheckedOutRefs, r) {
					combined.AllowCheckedOutRefs = append(combined.AllowCheckedOutRefs, r)
				}
			}
			if res.RejectWhole {
				combined.RejectWhole = true
				combined.WholeReason = res.WholeReason
				combined.WholeCause = res.WholeCause
				return combined, nil
			}
			for _, gr := range res.GroupRejections {
				if gr.GroupIndex < 0 || gr.GroupIndex >= len(curReq.Groups) || rejectedGroups[gr.GroupIndex] {
					continue
				}
				rejectedGroups[gr.GroupIndex] = true
				combined.GroupRejections = append(combined.GroupRejections, gr)
				curReq.Groups[gr.GroupIndex].Refused = true
				curReq.Groups[gr.GroupIndex].ClientReason = gr.Reason
				curReq.Groups[gr.GroupIndex].RefusalCause = gr.Cause
				for _, mIdx := range curReq.Groups[gr.GroupIndex].MemberIndices {
					curReq.Commands[mIdx].Refused = true
					curReq.Commands[mIdx].ClientReason = gr.Reason
					curReq.Commands[mIdx].RefusalCause = gr.Cause
				}
			}
		}
		return combined, nil
	})
}

// PreCommitPolicyRequest carries the checked commands, ordered push options,
// verified push certificate (when present), and verdict-scoped quarantine
// composite [object.Reader] to a server-mandated [PreCommitPolicyHook]
// immediately after [PushVerdict] and before object publication.
type PreCommitPolicyRequest struct {
	Format                object.Format
	Version               ProtocolVersion
	AuthenticatedUser     string
	PeerAddress           string
	RepositoryPath        string
	PushOptionsNegotiated bool
	PushOptions           []string
	Commands              []ResolvedPushCommand
	Groups                []CoalescedCommandGroup
	Certificate           CertificateEvidence
	Objects               object.Reader
}

// PreCommitPolicyResult reports whether a [PreCommitPolicyHook] accepted or
// refused the push as a whole.
type PreCommitPolicyResult struct {
	Accepted bool
	Reason   string
}

// PreCommitPolicyHook evaluates server-mandated pre-commit push policy before
// object publication and forces all admitted updates to commit in one atomic
// `reference.Updater.Update` batch (`AllowPartial: false`) even when the client
// omitted `atomic`.
type PreCommitPolicyHook interface {
	CheckPreCommit(ctx context.Context, req PreCommitPolicyRequest) (PreCommitPolicyResult, error)
}

// PreCommitPolicyHookFunc adapts a plain function to [PreCommitPolicyHook]. A
// nil function accepts the push.
type PreCommitPolicyHookFunc func(ctx context.Context, req PreCommitPolicyRequest) (PreCommitPolicyResult, error)

// CheckPreCommit invokes f(ctx, req), accepting when f is nil.
func (f PreCommitPolicyHookFunc) CheckPreCommit(ctx context.Context, req PreCommitPolicyRequest) (PreCommitPolicyResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in PreCommitPolicyHookFunc.CheckPreCommit is misuse")
	}
	if f == nil {
		return PreCommitPolicyResult{Accepted: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return PreCommitPolicyResult{}, err
	}
	return f(ctx, req)
}

// PushTakeoverRequest carries all selected, eligible coalesced command groups
// and published object access to [PushTakeover] after successful object
// publication.
type PushTakeoverRequest struct {
	Format                object.Format
	AuthenticatedUser     string
	PeerAddress           string
	RepositoryPath        string
	Atomic                bool
	PushOptionsNegotiated bool
	PushOptions           []string
	Commands              []ResolvedPushCommand
	Groups                []CoalescedCommandGroup
	Certificate           CertificateEvidence
	Objects               object.Reader
	Events                EventSink
	SendBand2             Band2WriterFunc
}

// PushTakeover executes custom or `proc-receive` handling for selected eligible
// coalesced groups after object publication.
type PushTakeover interface {
	ExecuteTakeover(ctx context.Context, req PushTakeoverRequest) ([]TakeoverCommandResult, error)
}

// PushTakeoverFunc adapts a plain function to [PushTakeover].
type PushTakeoverFunc func(ctx context.Context, req PushTakeoverRequest) ([]TakeoverCommandResult, error)

// ExecuteTakeover invokes f(ctx, req), failing with [*ServingFunctionFailedError] when f is nil.
func (f PushTakeoverFunc) ExecuteTakeover(ctx context.Context, req PushTakeoverRequest) ([]TakeoverCommandResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in PushTakeoverFunc.ExecuteTakeover is misuse")
	}
	if f == nil {
		return nil, &ServingFunctionFailedError{
			Service: ServiceReceivePack,
			Phase:   "takeover",
			Role:    "PushTakeover",
			Reason:  "nil PushTakeoverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

// FallThroughUpdateHook optionally checks each coalesced group that fell
// through from [PushTakeover] before the ordinary updater applies it (for
// example running the `update` hook after `proc-receive` fall-through).
type FallThroughUpdateHook interface {
	CheckFallThroughGroup(ctx context.Context, group CoalescedCommandGroup, cert CertificateEvidence, objs object.Reader, events EventSink, sendBand2 Band2WriterFunc) error
}

// FallThroughUpdateHookFunc adapts a plain function to [FallThroughUpdateHook].
type FallThroughUpdateHookFunc func(ctx context.Context, group CoalescedCommandGroup, cert CertificateEvidence, objs object.Reader, events EventSink, sendBand2 Band2WriterFunc) error

// CheckFallThroughGroup invokes f, returning nil when f is nil.
func (f FallThroughUpdateHookFunc) CheckFallThroughGroup(ctx context.Context, group CoalescedCommandGroup, cert CertificateEvidence, objs object.Reader, events EventSink, sendBand2 Band2WriterFunc) error {
	if ctx == nil {
		panic("transport: nil context.Context in FallThroughUpdateHookFunc.CheckFallThroughGroup is misuse")
	}
	if f == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, group, cert, objs, events, sendBand2)
}

// CommandExecutionState classifies the terminal execution state of one parsed
// push command in [ReceivePackRecord].
type CommandExecutionState uint8

const (
	// CommandStateNotApplied indicates that execution stopped before the command was attempted.
	CommandStateNotApplied CommandExecutionState = 0
	// CommandStateAppliedOrdinary indicates that the command was applied through ordinary server reference updates.
	CommandStateAppliedOrdinary CommandExecutionState = 1
	// CommandStateAppliedTakeover indicates that the command was applied by a takeover handler.
	CommandStateAppliedTakeover CommandExecutionState = 2
	// CommandStateRejectedBuiltIn indicates that built-in structural or policy validation rejected the command.
	CommandStateRejectedBuiltIn CommandExecutionState = 3
	// CommandStateRejectedVerdict indicates that a host push verdict or pre-commit hook rejected the command.
	CommandStateRejectedVerdict CommandExecutionState = 4
	// CommandStateRejectedTakeover indicates that a takeover handler rejected the command.
	CommandStateRejectedTakeover CommandExecutionState = 5
	// CommandStateRejectedBatch indicates that a reference store batch update rejected the command.
	CommandStateRejectedBatch CommandExecutionState = 6
	// CommandStateRejectedAtomic indicates that the command was aborted because another command in an atomic push failed.
	CommandStateRejectedAtomic CommandExecutionState = 7
	// CommandStateOutcomeUnknown indicates that a takeover or store error left the command's outcome indeterminate.
	CommandStateOutcomeUnknown CommandExecutionState = 8
)

// String returns the canonical name of s.
func (s CommandExecutionState) String() string {
	switch s {
	case CommandStateNotApplied:
		return "not-applied"
	case CommandStateAppliedOrdinary:
		return "applied-ordinary"
	case CommandStateAppliedTakeover:
		return "applied-takeover"
	case CommandStateRejectedBuiltIn:
		return "rejected-built-in"
	case CommandStateRejectedVerdict:
		return "rejected-verdict"
	case CommandStateRejectedTakeover:
		return "rejected-takeover"
	case CommandStateRejectedBatch:
		return "rejected-batch"
	case CommandStateRejectedAtomic:
		return "rejected-atomic"
	case CommandStateOutcomeUnknown:
		return "outcome-unknown"
	default:
		return fmt.Sprintf("CommandExecutionState(%d)", s)
	}
}

// Applied reports whether s represents a confirmed applied outcome.
func (s CommandExecutionState) Applied() bool {
	return s == CommandStateAppliedOrdinary || s == CommandStateAppliedTakeover
}

// PushCommandOutcome records the complete lifecycle and outcome of one parsed
// client [PushCommand] in [ReceivePackRecord].
type PushCommandOutcome struct {
	Index                int
	Command              PushCommand
	ResolvedName         reference.Name
	HasResolved          bool
	SymbolicChain        []reference.Name
	GroupIndex           int
	TakeoverSelected     bool
	TakeoverFellThrough  bool
	TakeoverDestinations []TakeoverDestinationReport
	State                CommandExecutionState
	HistoryRecorded      bool
	ClientReason         string
	Cause                error
}

// AppliedCoalescedUpdate describes one actually applied coalesced or
// takeover-reported reference update delivered to [PushNotifier] and
// post-receive / post-update hooks.
type AppliedCoalescedUpdate struct {
	Ref          reference.Name
	Old          object.ID
	New          object.ID
	FromTakeover bool
}

// PushNotification delivers the actual outcomes of a push once after reference
// updates complete.
type PushNotification struct {
	Format                object.Format
	AuthenticatedUser     string
	PeerAddress           string
	RepositoryPath        string
	PushOptionsNegotiated bool
	PushOptions           []string
	Certificate           CertificateEvidence
	Outcomes              []PushCommandOutcome
	AppliedUpdates        []AppliedCoalescedUpdate
	Objects               object.Reader
	Events                EventSink
	SendBand2             Band2WriterFunc
}

// PushNotifier receives [PushNotification] once after reference updates finish;
// any error returned by NotifyPush is recorded in [ReceivePackRecord] without
// changing established command outcomes.
type PushNotifier interface {
	NotifyPush(ctx context.Context, note PushNotification) error
}

// PushNotifierFunc adapts a plain function to [PushNotifier].
type PushNotifierFunc func(ctx context.Context, note PushNotification) error

// NotifyPush invokes f(ctx, note), returning nil when f is nil.
func (f PushNotifierFunc) NotifyPush(ctx context.Context, note PushNotification) error {
	if ctx == nil {
		panic("transport: nil context.Context in PushNotifierFunc.NotifyPush is misuse")
	}
	if f == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, note)
}

// DenyDeletesVerdict returns a [PushVerdict] that refuses branch deletions
// (`Old != null && New == null`) under `refs/heads/` without confusing
// creations or unchanged updates with deletion.
func DenyDeletesVerdict() PushVerdict {
	return PushVerdictFunc(func(_ context.Context, req PushVerdictRequest) (PushVerdictResult, error) {
		var res PushVerdictResult
		for _, g := range req.Groups {
			if g.Refused {
				continue
			}
			if !g.Old.IsNull() && g.New.IsNull() && strings.HasPrefix(g.ResolvedName.String(), "refs/heads/") {
				reason := "deletion of branch prohibited"
				res.GroupRejections = append(res.GroupRejections, GroupRejection{
					GroupIndex: g.GroupIndex,
					Reason:     reason,
					Cause: &VerdictRejectedError{
						Scope:    "deny-deletes",
						Commands: []PushCommand{{Old: g.Old, New: g.New, Ref: g.ResolvedName}},
						Reason:   reason,
					},
				})
			}
		}
		return res, nil
	})
}

// DenyNonFastForwardsVerdict returns a [PushVerdict] that refuses non-creation,
// non-deletion updates under `refs/heads/` unless `Old` is an ancestor of `New`
// in the quarantine composite graph (using optional accel when supplied).
func DenyNonFastForwardsVerdict(accel revision.GraphAccelerator) PushVerdict {
	return PushVerdictFunc(func(ctx context.Context, req PushVerdictRequest) (PushVerdictResult, error) {
		noFetchCtx := promisor.WithoutFetch(ctx)
		objs := req.Objects
		if accel != nil {
			objs = wrapReaderWithAccelerators(objs, accel, nil, nil)
		}
		var res PushVerdictResult
		for _, g := range req.Groups {
			if g.Refused || g.Old.IsNull() || g.New.IsNull() || g.Old == g.New {
				continue
			}
			if !strings.HasPrefix(g.ResolvedName.String(), "refs/heads/") {
				continue
			}
			oldObj, oErr := objs.Object(noFetchCtx, g.Old)
			if oErr != nil {
				if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
					reason := "non-fast-forward"
					res.GroupRejections = append(res.GroupRejections, GroupRejection{
						GroupIndex: g.GroupIndex,
						Reason:     reason,
						Cause: &VerdictRejectedError{
							Scope:    "deny-non-fast-forwards",
							Commands: []PushCommand{{Old: g.Old, New: g.New, Ref: g.ResolvedName}},
							Reason:   reason,
						},
					})
					continue
				}
				return res, oErr
			}
			newObj, nErr := objs.Object(noFetchCtx, g.New)
			if nErr != nil {
				return res, nErr
			}
			oldCm, cErr1 := peelObjectToCommit(noFetchCtx, oldObj, objs)
			newCm, cErr2 := peelObjectToCommit(noFetchCtx, newObj, objs)
			if cErr1 != nil || cErr2 != nil {
				reason := "non-fast-forward"
				res.GroupRejections = append(res.GroupRejections, GroupRejection{
					GroupIndex: g.GroupIndex,
					Reason:     reason,
					Cause: &VerdictRejectedError{
						Scope:    "deny-non-fast-forwards",
						Commands: []PushCommand{{Old: g.Old, New: g.New, Ref: g.ResolvedName}},
						Reason:   reason,
					},
				})
				continue
			}
			ancRes, aErr := revision.IsAncestor(noFetchCtx, oldCm, newCm)
			if aErr != nil {
				return res, aErr
			}
			if !ancRes.IsAncestor {
				reason := "non-fast-forward"
				res.GroupRejections = append(res.GroupRejections, GroupRejection{
					GroupIndex: g.GroupIndex,
					Reason:     reason,
					Cause: &VerdictRejectedError{
						Scope:    "deny-non-fast-forwards",
						Commands: []PushCommand{{Old: g.Old, New: g.New, Ref: g.ResolvedName}},
						Reason:   reason,
					},
				})
			}
		}
		return res, nil
	})
}

// CheckedOutBranchPolicy selects how [NewCheckedOutBranchVerdict] handles
// updates or deletions of branches checked out in a worktree.
type CheckedOutBranchPolicy uint8

const (
	// CheckedOutRefuse rejects pushes to a branch checked out in a worktree.
	CheckedOutRefuse CheckedOutBranchPolicy = 0
	// CheckedOutWarn allows the push while emitting a warning message on sideband 2.
	CheckedOutWarn CheckedOutBranchPolicy = 1
	// CheckedOutIgnore allows the push without updating any worktree or emitting a warning.
	CheckedOutIgnore CheckedOutBranchPolicy = 2
	// CheckedOutUpdateInstead updates the clean checked-out worktree alongside the branch update.
	CheckedOutUpdateInstead CheckedOutBranchPolicy = 3
)

// Valid reports whether p is a defined [CheckedOutBranchPolicy] constant.
func (p CheckedOutBranchPolicy) Valid() bool {
	return p <= CheckedOutUpdateInstead
}

// String returns "refuse", "warn", "ignore", or "updateInstead".
func (p CheckedOutBranchPolicy) String() string {
	switch p {
	case CheckedOutRefuse:
		return "refuse"
	case CheckedOutWarn:
		return "warn"
	case CheckedOutIgnore:
		return "ignore"
	case CheckedOutUpdateInstead:
		return "updateInstead"
	default:
		return fmt.Sprintf("CheckedOutBranchPolicy(%d)", p)
	}
}

// NewCheckedOutBranchVerdict constructs a [PushVerdict] enforcing updateMode
// for checked-out branch updates and deleteMode for checked-out branch
// deletions across all worktrees in worktrees, resolving slot identities
// through refSource (such as [github.com/greatliontech/git-go/reference/namespace.Wrap]
// so namespaced pushes compare the prefixed destination against worktree `HEAD`
// chains), refusing [CheckedOutUpdateInstead] with [*InvalidServingPolicyError]
// unless porcelain checkout composition supplies an explicit handler.
func NewCheckedOutBranchVerdict(
	worktrees reference.CheckedOutWorktreeSource,
	refSource ReferenceSource,
	updateMode CheckedOutBranchPolicy,
	deleteMode CheckedOutBranchPolicy,
) (PushVerdict, error) {
	if !updateMode.Valid() || updateMode == CheckedOutUpdateInstead {
		return nil, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "UpdateMode",
			Value:   updateMode.String(),
			Reason:  "updateInstead requires porcelain checkout composition; CheckedOutBranchVerdict supports refuse, warn, and ignore",
		}
	}
	if !deleteMode.Valid() || deleteMode == CheckedOutUpdateInstead {
		return nil, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "DeleteMode",
			Value:   deleteMode.String(),
			Reason:  "invalid CheckedOutBranchPolicy for branch deletion",
		}
	}
	return PushVerdictFunc(func(ctx context.Context, req PushVerdictRequest) (PushVerdictResult, error) {
		if worktrees == nil {
			return PushVerdictResult{}, nil
		}
		checkedSlots, checkedFullNames, err := collectCheckedOutTargets(ctx, worktrees)
		if err != nil {
			return PushVerdictResult{}, err
		}
		if len(checkedSlots) == 0 && len(checkedFullNames) == 0 {
			return PushVerdictResult{}, nil
		}

		var res PushVerdictResult
		for _, g := range req.Groups {
			if g.Refused {
				continue
			}
			slot := reference.ResolveSlotIdentity(refSource, g.ResolvedName.String())
			isCheckedOut := false
			if slot.Store.IsSet() {
				isCheckedOut = checkedSlots[slot]
			} else {
				isCheckedOut = checkedFullNames[slot.FullName]
			}
			if !isCheckedOut {
				continue
			}

			isDelete := !g.Old.IsNull() && g.New.IsNull()
			mode := updateMode
			reason := "branch is currently checked out"
			if isDelete {
				mode = deleteMode
				reason = "deletion of the current branch prohibited"
			}
			switch mode {
			case CheckedOutRefuse:
				res.GroupRejections = append(res.GroupRejections, GroupRejection{
					GroupIndex: g.GroupIndex,
					Reason:     reason,
					Cause: &VerdictRejectedError{
						Scope:    "checked-out-branch",
						Commands: []PushCommand{{Old: g.Old, New: g.New, Ref: g.ResolvedName}},
						Reason:   reason,
					},
				})
			case CheckedOutWarn:
				res.AllowCheckedOutRefs = append(res.AllowCheckedOutRefs, g.ResolvedName)
				if slot.FullName != "" && slot.FullName != g.ResolvedName.String() {
					res.AllowCheckedOutRefs = append(res.AllowCheckedOutRefs, reference.RawName(slot.FullName))
				}
				warnMsg := fmt.Sprintf("warning: updating the current branch (%s)\n", g.ResolvedName)
				if isDelete {
					warnMsg = fmt.Sprintf("warning: deleting the current branch (%s)\n", g.ResolvedName)
				}
				emitEvent(req.Events, Event{
					Kind:    EventNotice,
					Service: ServiceReceivePack,
					Phase:   "checked-out-branch",
					Message: []byte(warnMsg),
				})
				req.SendBand2.WriteBand2([]byte(warnMsg))
			case CheckedOutIgnore:
				res.AllowCheckedOutRefs = append(res.AllowCheckedOutRefs, g.ResolvedName)
				if slot.FullName != "" && slot.FullName != g.ResolvedName.String() {
					res.AllowCheckedOutRefs = append(res.AllowCheckedOutRefs, reference.RawName(slot.FullName))
				}
			}
		}
		return res, nil
	}), nil
}

func collectCheckedOutTargets(ctx context.Context, src reference.CheckedOutWorktreeSource) (map[reference.SlotIdentity]bool, map[string]bool, error) {
	targets, err := reference.CollectCheckedOutTargets(ctx, src)
	if err != nil {
		return nil, nil, err
	}
	slots := make(map[reference.SlotIdentity]bool, len(targets))
	names := make(map[string]bool, len(targets))
	for _, t := range targets {
		if t.Slot.Store.IsSet() {
			slots[t.Slot] = true
		}
		names[t.Slot.FullName] = true
	}
	return slots, names, nil
}

// CheckedObjectFinding represents one raw-object or metadata diagnostic finding
// produced by [RawObjectInspector] or [MetadataBlobInspector].
type CheckedObjectFinding struct {
	Check          check.ID
	ObjectID       object.ID
	Message        string
	BlobSize       uint64
	LargeThreshold int64
}

// RawObjectInspector inspects raw received object payloads (`policy/objpolicy`
// adapts to this seam in Tier 3 without Tier 1 `transport` importing
// `policy/*`).
type RawObjectInspector interface {
	InspectRawObject(ctx context.Context, id object.ID, kind object.Kind, raw []byte) ([]CheckedObjectFinding, error)
}

// RawObjectInspectorFunc adapts a plain function to [RawObjectInspector].
type RawObjectInspectorFunc func(ctx context.Context, id object.ID, kind object.Kind, raw []byte) ([]CheckedObjectFinding, error)

// InspectRawObject invokes f, returning nil when f is nil.
func (f RawObjectInspectorFunc) InspectRawObject(ctx context.Context, id object.ID, kind object.Kind, raw []byte) ([]CheckedObjectFinding, error) {
	if ctx == nil {
		panic("transport: nil context.Context in RawObjectInspectorFunc.InspectRawObject is misuse")
	}
	if f == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, id, kind, raw)
}

// MetadataBlobInspector inspects `.gitmodules` or `.gitattributes` blob bytes
// referenced by an arrived tree.
type MetadataBlobInspector interface {
	InspectMetadataBlob(ctx context.Context, fileName string, blobID object.ID, content []byte) ([]CheckedObjectFinding, error)
}

// MetadataBlobInspectorFunc adapts a plain function to [MetadataBlobInspector].
type MetadataBlobInspectorFunc func(ctx context.Context, fileName string, blobID object.ID, content []byte) ([]CheckedObjectFinding, error)

// InspectMetadataBlob invokes f, returning nil when f is nil.
func (f MetadataBlobInspectorFunc) InspectMetadataBlob(ctx context.Context, fileName string, blobID object.ID, content []byte) ([]CheckedObjectFinding, error) {
	if ctx == nil {
		panic("transport: nil context.Context in MetadataBlobInspectorFunc.InspectMetadataBlob is misuse")
	}
	if f == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, fileName, blobID, content)
}

// ArrivedObjectCheckOptions configures [NewArrivedObjectCheckerVerdict].
type ArrivedObjectCheckOptions struct {
	Catalog            *check.Catalog
	Policy             check.Policy
	SkipIDs            map[object.ID]bool
	PromisedIDs        map[object.ID]bool
	LargeBlobThreshold opt.Val[int64]
	RawInspector       RawObjectInspector
	MetadataInspector  MetadataBlobInspector
}

// DefaultArrivedObjectCheckOptions returns default [ArrivedObjectCheckOptions].
func DefaultArrivedObjectCheckOptions() ArrivedObjectCheckOptions {
	return ArrivedObjectCheckOptions{}
}

func defaultBuiltInMetadataSeverity(id check.ID) (check.Severity, bool) {
	switch id {
	case "gitmodulesMissing", "gitmodulesBlob", "gitmodulesLarge", "gitmodulesSymlink":
		return check.SeverityError, true
	case "gitattributesMissing", "gitattributesBlob", "gitattributesLarge", "gitattributesSymlink":
		return check.SeverityError, true
	default:
		return "", false
	}
}

// NewArrivedObjectCheckerVerdict constructs the ready-made arrived-object and
// arrived-tree contextual metadata checker verdict, rejecting the whole push on
// any refusing finding.
func NewArrivedObjectCheckerVerdict(opts ArrivedObjectCheckOptions) (PushVerdict, error) {
	if thresh, ok := opts.LargeBlobThreshold.Get(); ok && thresh < 0 {
		return nil, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "LargeBlobThreshold",
			Value:   strconv.FormatInt(thresh, 10),
			Reason:  "negative LargeBlobThreshold",
		}
	}
	resolved, err := check.Resolve(opts.Catalog, opts.Policy, defaultBuiltInMetadataSeverity)
	if err != nil {
		return nil, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Policy",
			Reason:  err.Error(),
			Cause:   err,
		}
	}

	rawInsp := opts.RawInspector
	if fn, ok := rawInsp.(RawObjectInspectorFunc); ok && fn == nil {
		rawInsp = nil
	}
	metaInsp := opts.MetadataInspector
	if fn, ok := metaInsp.(MetadataBlobInspectorFunc); ok && fn == nil {
		metaInsp = nil
	}

	return PushVerdictFunc(func(ctx context.Context, req PushVerdictRequest) (PushVerdictResult, error) {
		noFetchCtx := promisor.WithoutFetch(ctx)
		arrivedSizeByID := make(map[object.ID]uint64, len(req.Sets.ArrivedEntries))
		arrivedSet := make(map[object.ID]bool, len(req.Sets.ArrivedEntries))
		for _, ent := range req.Sets.ArrivedEntries {
			arrivedSet[ent.ID] = true
			arrivedSizeByID[ent.ID] = ent.Size
		}

		applyFinding := func(f CheckedObjectFinding) (reject bool, reason string) {
			if opts.SkipIDs[f.ObjectID] {
				return false, ""
			}
			_, effSev := resolved.EffectiveSeverity(f.Check)
			if effSev == "" {
				effSev = check.SeverityError
			}
			switch effSev {
			case check.SeverityError, check.SeverityFatal:
				msg := fmt.Sprintf("object %s: %s", f.ObjectID, f.Check)
				if f.Message != "" {
					msg += ": " + f.Message
				}
				return true, msg
			case check.SeverityWarning:
				warnMsg := fmt.Sprintf("warning: object %s: %s\n", f.ObjectID, f.Check)
				emitEvent(req.Events, Event{
					Kind:    EventNotice,
					Service: ServiceReceivePack,
					Phase:   "fsck",
					Message: []byte(warnMsg),
				})
				req.SendBand2.WriteBand2([]byte(warnMsg))
			}
			return false, ""
		}

		rejectWhole := func(reason string) PushVerdictResult {
			return PushVerdictResult{
				RejectWhole: true,
				WholeReason: reason,
				WholeCause: &VerdictRejectedError{
					Scope:  "object-checker",
					Reason: reason,
				},
			}
		}

		checkedDistinct := make(map[object.ID]bool, len(req.Sets.ArrivedEntries))
		for _, ent := range req.Sets.ArrivedEntries {
			if checkedDistinct[ent.ID] {
				continue
			}
			checkedDistinct[ent.ID] = true

			obj, oErr := req.Objects.Object(noFetchCtx, ent.ID)
			if oErr != nil {
				return PushVerdictResult{}, oErr
			}

			if rawInsp != nil && !opts.SkipIDs[ent.ID] {
				rawBytes, bErr := object.ReadAll(noFetchCtx, obj)
				if bErr != nil {
					return PushVerdictResult{}, bErr
				}
				findings, iErr := rawInsp.InspectRawObject(noFetchCtx, ent.ID, ent.Kind, rawBytes)
				if iErr != nil {
					return PushVerdictResult{}, &ServingFunctionFailedError{
						Service: ServiceReceivePack,
						Phase:   "object-checker",
						Role:    "RawObjectInspector",
						ID:      ent.ID,
						Reason:  iErr.Error(),
						Cause:   iErr,
					}
				}
				for _, f := range findings {
					if !f.ObjectID.IsSet() {
						f.ObjectID = ent.ID
					}
					if rej, reason := applyFinding(f); rej {
						return rejectWhole(reason), nil
					}
				}
			}

			if ent.Kind != object.KindTree {
				continue
			}

			// inspect metadata files named by EVERY arrived tree!
			var tr object.Tree
			if t, ok := obj.(object.Tree); ok {
				tr = t
			} else {
				wrapped, wErr := object.NewLazyObject(ent.ID, object.KindTree, obj, req.Objects)
				if wErr != nil {
					return PushVerdictResult{}, wErr
				}
				tr = wrapped.(object.Tree)
			}
			entries, tErr := tr.Entries(noFetchCtx)
			if tErr != nil {
				return PushVerdictResult{}, tErr
			}
			for _, te := range entries {
				teName := te.Name()
				teMode := te.Mode()
				teID := te.TargetID()
				var prefix string
				switch teName {
				case ".gitmodules":
					prefix = "gitmodules"
				case ".gitattributes":
					prefix = "gitattributes"
				default:
					continue
				}
				if teMode == object.ModeDir || teMode == object.ModeGitlink {
					continue
				}
				if teMode == object.ModeSymlink {
					if rej, reason := applyFinding(CheckedObjectFinding{
						Check:    check.ID(prefix + "Symlink"),
						ObjectID: ent.ID,
						Message:  teName + " is a symbolic link",
					}); rej {
						return rejectWhole(reason), nil
					}
					continue
				}
				// Check arrived large-blob threshold before reading arrived blob content
				// (blobs equal to the threshold remain admitted; held blobs retain full-content checks).
				if thresh, hasThreshold := opts.LargeBlobThreshold.Get(); arrivedSet[teID] && hasThreshold && arrivedSizeByID[teID] > uint64(thresh) {
					if rej, reason := applyFinding(CheckedObjectFinding{
						Check:          check.ID(prefix + "Large"),
						ObjectID:       teID,
						BlobSize:       arrivedSizeByID[teID],
						LargeThreshold: thresh,
						Message:        fmt.Sprintf("%s blob size %d exceeds threshold %d", teName, arrivedSizeByID[teID], thresh),
					}); rej {
						return rejectWhole(reason), nil
					}
					continue
				}

				mObj, mErr := req.Objects.Object(noFetchCtx, teID)
				if mErr != nil {
					if opts.PromisedIDs[teID] || errors.Is(mErr, promisor.ErrPromised) {
						// promised absence is unexamined without metadata refusal!
						continue
					}
					if errors.Is(mErr, object.ErrNotFound) {
						if rej, reason := applyFinding(CheckedObjectFinding{
							Check:    check.ID(prefix + "Missing"),
							ObjectID: teID,
							Message:  fmt.Sprintf("unable to read %s blob %s", teName, teID),
						}); rej {
							return rejectWhole(reason), nil
						}
						continue
					}
					return PushVerdictResult{}, mErr
				}
				if mObj.Kind() != object.KindBlob {
					if rej, reason := applyFinding(CheckedObjectFinding{
						Check:    check.ID(prefix + "Blob"),
						ObjectID: teID,
						Message:  fmt.Sprintf("%s object %s is %s, not a blob", teName, teID, mObj.Kind()),
					}); rej {
						return rejectWhole(reason), nil
					}
					continue
				}
				if metaInsp != nil && !opts.SkipIDs[teID] {
					content, cErr := object.ReadAll(noFetchCtx, mObj)
					if cErr != nil {
						return PushVerdictResult{}, cErr
					}
					mFindings, iErr := metaInsp.InspectMetadataBlob(noFetchCtx, teName, teID, content)
					if iErr != nil {
						return PushVerdictResult{}, &ServingFunctionFailedError{
							Service: ServiceReceivePack,
							Phase:   "metadata-checker",
							Role:    "MetadataBlobInspector",
							ID:      teID,
							Reason:  iErr.Error(),
							Cause:   iErr,
						}
					}
					for _, f := range mFindings {
						if !f.ObjectID.IsSet() {
							f.ObjectID = teID
						}
						if rej, reason := applyFinding(f); rej {
							return rejectWhole(reason), nil
						}
					}
				}
			}
		}
		return PushVerdictResult{}, nil
	}), nil
}

// ReceiveHooksOptions configures [NewReceiveHooks] for external pre-receive,
// update, post-receive, and post-update hook execution under
// [ProgramAuthorizer], [ProcessStreamer], and [QuarantineDirectoryMaterializer].
type ReceiveHooksOptions struct {
	PreReceiveProgram  string
	UpdateProgram      string
	PostReceiveProgram string
	PostUpdateProgram  string
	BaseEnv            []string
	WorkingDir         string
	MaxOutputBytes     int
	IdleTimeout        time.Duration
	ForwardToBand2     bool
	Authorizer         ProgramAuthorizer
	Streamer           ProcessStreamer
	HookMaterializer   QuarantineDirectoryMaterializer
}

// DefaultReceiveHooksOptions returns default [ReceiveHooksOptions] with a 64 KiB
// output capture cap and a 5-minute idle timeout.
func DefaultReceiveHooksOptions() ReceiveHooksOptions {
	return ReceiveHooksOptions{
		MaxOutputBytes: 64 * 1024,
		IdleTimeout:    5 * time.Minute,
	}
}

// ReceiveHooks bundles the composed pre-publication [PushVerdict] (`pre-receive`
// + ordinary `update`), post-takeover [FallThroughUpdateHook] (`update` for
// `proc-receive` fall-through groups), and post-publication [PushNotifier]
// (`post-receive` + `post-update`) constructed by [NewReceiveHooks].
type ReceiveHooks struct {
	Verdict     PushVerdict
	FallThrough FallThroughUpdateHook
	Notifier    PushNotifier
}

func runSingleReceiveHook(
	ctx context.Context,
	hookName string,
	program string,
	args []string,
	env []string,
	workDir string,
	stdinBytes []byte,
	cmds []PushCommand,
	opts ReceiveHooksOptions,
	events EventSink,
	sendBand2 Band2WriterFunc,
) error {
	if program == "" {
		return nil
	}
	proc, err := startReceiveHookProcess(ctx, hookName, cmds, ProcessRequest{
		Program:    program,
		Args:       slices.Clone(args),
		Env:        slices.Clone(env),
		WorkingDir: workDir,
		Role:       hookName,
	}, opts.Authorizer, opts.Streamer)
	if err != nil {
		return err
	}
	defer func() { _ = proc.Close() }()

	idle := opts.IdleTimeout
	if idle <= 0 {
		idle = 5 * time.Minute
	}
	maxOut := cmp.Or(opts.MaxOutputBytes, 64*1024)
	if maxOut < 0 {
		maxOut = 64 * 1024
	}

	var (
		didTimeout atomic.Bool
		timerMu    sync.Mutex
		timer      *time.Timer
	)
	timer = time.AfterFunc(idle, func() {
		didTimeout.Store(true)
		_ = proc.Close()
	})
	touchIdle := func() {
		timerMu.Lock()
		if !didTimeout.Load() && timer != nil {
			timer.Reset(idle)
		}
		timerMu.Unlock()
	}

	var stopCancel func() bool
	var afterDone chan struct{}
	if ctx.Done() != nil {
		afterDone = make(chan struct{})
		stopCancel = context.AfterFunc(ctx, func() {
			defer close(afterDone)
			_ = proc.Close()
		})
	}
	cleanupTimers := func() {
		timerMu.Lock()
		if timer != nil {
			timer.Stop()
		}
		timerMu.Unlock()
		if stopCancel != nil && !stopCancel() {
			<-afterDone
		}
	}

	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		in := proc.Stdin()
		if in == nil {
			return
		}
		remaining := stdinBytes
		for len(remaining) > 0 {
			chunk := remaining
			if len(chunk) > 32*1024 {
				chunk = chunk[:32*1024]
			}
			n, wErr := in.Write(chunk)
			if n > 0 {
				touchIdle()
				remaining = remaining[n:]
			}
			if wErr != nil {
				break
			}
		}
		_ = in.Close()
	}()

	var stdoutBuf bytes.Buffer
	if out := proc.Stdout(); out != nil {
		var scratch [4096]byte
		for {
			n, rErr := out.Read(scratch[:])
			if n > 0 {
				touchIdle()
				if rem := maxOut - stdoutBuf.Len(); rem > 0 {
					_, _ = stdoutBuf.Write(scratch[:min(n, rem)])
				}
			}
			if rErr != nil {
				break
			}
		}
		_ = out.Close()
	}

	exitCode, waitErr := proc.Wait()
	_ = proc.Close()
	<-stdinDone
	cleanupTimers()
	timedOut := didTimeout.Load()

	combinedOut := slices.Concat(stdoutBuf.Bytes(), proc.Stderr())
	var b2 Band2WriterFunc
	if opts.ForwardToBand2 {
		b2 = sendBand2
	}
	captured := emitHookStderr(combinedOut, maxOut, hookName, events, b2)

	if !timedOut && ctx.Err() != nil {
		return ctx.Err()
	}
	if timedOut {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &PushHookRefusedError{
			Hook:     hookName,
			Commands: slices.Clone(cmds),
			Output:   captured,
			Reason:   fmt.Sprintf("%s hook timed out", hookName),
		}
	}
	if waitErr != nil || exitCode != 0 {
		if ctx.Err() != nil && waitErr != nil && (errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded)) {
			return ctx.Err()
		}
		return &PushHookRefusedError{
			Hook:        hookName,
			Commands:    slices.Clone(cmds),
			ExitCode:    exitCode,
			HasExitCode: true,
			Output:      captured,
			Reason:      cmp.Or(captured, fmt.Sprintf("%s hook declined (exit=%d)", hookName, exitCode)),
			Cause:       waitErr,
		}
	}
	return nil
}

// NewReceiveHooks constructs [ReceiveHooks] (`pre-receive`, `update`,
// `post-receive`, and `post-update`) enforcing [ProgramAuthorizer],
// pre-publication quarantine directory availability, post-publication auxiliary
// certificate blob visibility, and bounded event / band-2 output forwarding.
func NewReceiveHooks(opts ReceiveHooksOptions) ReceiveHooks {
	verdict := PushVerdictFunc(func(ctx context.Context, req PushVerdictRequest) (PushVerdictResult, error) {
		var eligibleCmds []PushCommand
		var ordinaryGroups []CoalescedCommandGroup
		for _, g := range req.Groups {
			if g.Refused {
				continue
			}
			eligibleCmds = append(eligibleCmds, PushCommand{
				Old: g.Old,
				New: g.New,
				Ref: g.ResolvedName,
			})
			if !g.TakeoverSelected {
				ordinaryGroups = append(ordinaryGroups, g)
			}
		}
		if len(eligibleCmds) == 0 {
			return PushVerdictResult{}, nil
		}
		needPrePub := opts.PreReceiveProgram != "" || (opts.UpdateProgram != "" && len(ordinaryGroups) > 0)
		if !needPrePub {
			return PushVerdictResult{}, nil
		}

		// pre-publication program hooks REQUIRE a Git-readable quarantine directory
		// view!
		if opts.HookMaterializer == nil {
			err := &PushHookRefusedError{
				Hook:     cmp.Or(opts.PreReceiveProgram, opts.UpdateProgram),
				Commands: slices.Clone(eligibleCmds),
				Reason:   "pre-publication hook requires a Git-readable quarantine directory representation",
			}
			return PushVerdictResult{
				RejectWhole: true,
				WholeReason: "pre-receive hook declined",
				WholeCause:  err,
			}, nil
		}
		var certBytes []byte
		if req.Certificate.Present {
			certBytes = req.Certificate.Certificate.WireBytes()
		}
		view, mErr := opts.HookMaterializer.MaterializeHookView(ctx, true, req.Objects, certBytes)
		if mErr != nil {
			var phr *PushHookRefusedError
			if !errors.As(mErr, &phr) {
				mErr = &PushHookRefusedError{
					Hook:     "quarantine",
					Commands: slices.Clone(eligibleCmds),
					Reason:   "failed materializing quarantine view for pre-publication hook",
					Cause:    mErr,
				}
			}
			return PushVerdictResult{
				RejectWhole: true,
				WholeReason: "pre-receive hook declined",
				WholeCause:  mErr,
			}, nil
		}
		defer func() { _ = view.Close.Close() }()

		workDir := cmp.Or(opts.WorkingDir, view.Dir)
		baseHookEnv := slices.Concat(opts.BaseEnv, view.Env, FormatPushCertHookEnv(req.Certificate))

		if opts.PreReceiveProgram != "" {
			preEnv := slices.Concat(baseHookEnv, FormatPushOptionsHookEnv(req.PushOptionsNegotiated, req.PushOptions))
			stdin := FormatReceiveHookStdin(eligibleCmds)
			if hErr := runSingleReceiveHook(ctx, "pre-receive", opts.PreReceiveProgram, nil, preEnv, workDir, stdin, eligibleCmds, opts, req.Events, req.SendBand2); hErr != nil {
				if errors.Is(hErr, ErrProgramRefused) || (ctx.Err() != nil && (errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded))) {
					return PushVerdictResult{}, hErr
				}
				return PushVerdictResult{
					RejectWhole: true,
					WholeReason: "pre-receive hook declined",
					WholeCause:  hErr,
				}, nil
			}
		}

		var res PushVerdictResult
		if opts.UpdateProgram != "" {
			for _, g := range ordinaryGroups {
				gCmd := PushCommand{Old: g.Old, New: g.New, Ref: g.ResolvedName}
				args := []string{g.ResolvedName.String(), g.Old.String(), g.New.String()}
				if hErr := runSingleReceiveHook(ctx, "update", opts.UpdateProgram, args, baseHookEnv, workDir, nil, []PushCommand{gCmd}, opts, req.Events, req.SendBand2); hErr != nil {
					if errors.Is(hErr, ErrProgramRefused) || (ctx.Err() != nil && (errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded))) {
						return res, hErr
					}
					res.GroupRejections = append(res.GroupRejections, GroupRejection{
						GroupIndex: g.GroupIndex,
						Reason:     "hook declined",
						Cause:      hErr,
					})
				}
			}
		}
		return res, nil
	})

	fallThrough := FallThroughUpdateHookFunc(func(ctx context.Context, group CoalescedCommandGroup, cert CertificateEvidence, objs object.Reader, events EventSink, sendBand2 Band2WriterFunc) error {
		if opts.UpdateProgram == "" {
			return nil
		}
		env := slices.Clone(opts.BaseEnv)
		workDir := opts.WorkingDir
		var closeAux HookAuxiliaryCloseFunc
		if opts.HookMaterializer != nil {
			var certBytes []byte
			if cert.Present {
				certBytes = cert.Certificate.WireBytes()
			}
			view, mErr := opts.HookMaterializer.MaterializeHookView(ctx, false, objs, certBytes)
			if mErr != nil {
				return &PushHookRefusedError{
					Hook:     "update",
					Commands: []PushCommand{{Old: group.Old, New: group.New, Ref: group.ResolvedName}},
					Reason:   "failed materializing object view for fall-through update hook",
					Cause:    mErr,
				}
			}
			closeAux = view.Close
			env = append(env, view.Env...)
			if workDir == "" && view.Dir != "" {
				workDir = view.Dir
			}
		}
		defer func() { _ = closeAux.Close() }()

		env = append(env, FormatPushCertHookEnv(cert)...)
		gCmd := PushCommand{Old: group.Old, New: group.New, Ref: group.ResolvedName}
		args := []string{group.ResolvedName.String(), group.Old.String(), group.New.String()}
		return runSingleReceiveHook(ctx, "update", opts.UpdateProgram, args, env, workDir, nil, []PushCommand{gCmd}, opts, events, sendBand2)
	})

	notifier := PushNotifierFunc(func(ctx context.Context, note PushNotification) error {
		// run no post-hook when no update was applied!
		if len(note.AppliedUpdates) == 0 || (opts.PostReceiveProgram == "" && opts.PostUpdateProgram == "") {
			return nil
		}
		env := slices.Clone(opts.BaseEnv)
		workDir := opts.WorkingDir
		var closeAux HookAuxiliaryCloseFunc
		if opts.HookMaterializer != nil {
			var certBytes []byte
			if note.Certificate.Present {
				certBytes = note.Certificate.Certificate.WireBytes()
			}
			view, mErr := opts.HookMaterializer.MaterializeHookView(ctx, false, note.Objects, certBytes)
			if mErr != nil {
				return mErr
			}
			closeAux = view.Close
			env = append(env, view.Env...)
			if workDir == "" && view.Dir != "" {
				workDir = view.Dir
			}
		}
		defer func() { _ = closeAux.Close() }()

		env = append(env, FormatPushCertHookEnv(note.Certificate)...)

		cmds := make([]PushCommand, len(note.AppliedUpdates))
		refArgs := make([]string, len(note.AppliedUpdates))
		for i, u := range note.AppliedUpdates {
			cmds[i] = PushCommand{Old: u.Old, New: u.New, Ref: u.Ref}
			refArgs[i] = u.Ref.String()
		}

		var firstErr error
		if opts.PostReceiveProgram != "" {
			postEnv := slices.Concat(env, FormatPushOptionsHookEnv(note.PushOptionsNegotiated, note.PushOptions))
			stdin := FormatReceiveHookStdin(cmds)
			if err := runSingleReceiveHook(ctx, "post-receive", opts.PostReceiveProgram, nil, postEnv, workDir, stdin, cmds, opts, note.Events, note.SendBand2); err != nil {
				firstErr = err
			}
		}
		if opts.PostUpdateProgram != "" {
			if err := runSingleReceiveHook(ctx, "post-update", opts.PostUpdateProgram, refArgs, env, workDir, nil, cmds, opts, note.Events, note.SendBand2); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	})

	return ReceiveHooks{
		Verdict:     verdict,
		FallThrough: fallThrough,
		Notifier:    notifier,
	}
}

// ReceivePackFeatures configures the protocol capabilities offered by
// [ServeReceivePack] using plain scalar fields paired with
// [DefaultReceivePackFeatures].
type ReceivePackFeatures struct {
	DeleteRefs                bool
	ReportStatusV2            bool
	Atomic                    bool
	PushOptions               bool
	Quiet                     bool
	AllowShallowUpdate        bool
	AdvertiseSHA1ObjectFormat bool
	Agent                     string
	SessionID                 string
}

// DefaultReceivePackFeatures returns standard receive-pack capability offers
// (`DeleteRefs`, `ReportStatusV2`, `Atomic`, `PushOptions`, and `Quiet` enabled).
func DefaultReceivePackFeatures() ReceivePackFeatures {
	return ReceivePackFeatures{
		DeleteRefs:     true,
		ReportStatusV2: true,
		Atomic:         true,
		PushOptions:    true,
		Quiet:          true,
	}
}

// ReceivePackLimits holds finite serving and inbound pack-receipt bounds for
// [ServeReceivePack].
//
// Zero count or byte bounds permit none; use [DefaultReceivePackLimits] for
// standard finite bounds.
type ReceivePackLimits struct {
	Wire                WireLimits
	MaxCommands         int
	MaxPushOptions      int
	MaxPushOptionBytes  int
	MaxCertificateBytes int
	MaxShallowIDs       int
	MaxPackBytes        uint64
	MaxWholeObjectBytes uint64
	MaxDeltaResultBytes uint64
	MaxDeltaChainDepth  uint64
	MaxWorkspaceBytes   uint64
}

// DefaultReceivePackLimits returns standard finite [ReceivePackLimits].
func DefaultReceivePackLimits() ReceivePackLimits {
	return ReceivePackLimits{
		Wire:                DefaultWireLimits(),
		MaxCommands:         16384,
		MaxPushOptions:      1024,
		MaxPushOptionBytes:  65536,
		MaxCertificateBytes: 1 << 20,
		MaxShallowIDs:       16384,
		MaxPackBytes:        2 << 30,
		MaxWholeObjectBytes: 512 << 20,
		MaxDeltaResultBytes: 512 << 20,
		MaxDeltaChainDepth:  500,
		MaxWorkspaceBytes:   512 << 20,
	}
}

// DefaultTargetKindRule enforces native Git's structural reference target kind
// rule: references under `refs/heads/` must target a commit (`object.KindCommit`).
func DefaultTargetKindRule(resolved reference.Name) (object.Kind, bool) {
	if strings.HasPrefix(resolved.String(), "refs/heads/") {
		return object.KindCommit, true
	}
	return 0, false
}

// ReceivePackOptions configures [ServeReceivePack] using narrow capabilities
// and plain scalar fields paired with [DefaultReceivePackOptions].
//
// `References` supplies the served reference view (such as a
// [github.com/greatliontech/git-go/reference/namespace.Wrap] view or
// visible-reference projection) advertised to the client and used for
// served-view object authority. `AllReferences` is optional: when non-nil, it
// supplies the unprojected repository reference source used for destination
// symbolic resolution and the repository-wide `RepositoryNew` baseline without
// exposing hidden references in advertisement or object-link authority.
type ReceivePackOptions struct {
	Format                  object.Format
	Objects                 object.Reader
	Persister               object.Persister
	Publisher               pack.IndexedPackPublisher
	QuarantineOpener        QuarantineOpener
	References              ReferenceSource
	AllReferences           ReferenceSource
	Updater                 reference.Updater
	Shallow                 shallow.Store
	GraphAccelerator        revision.GraphAccelerator
	ReachabilityAccelerator revision.ObjectReachabilityAccelerator
	MembershipProvider      MembershipProvider
	IDPolicy                IDPolicy
	ProofPolicy             ProofPolicy
	MembershipBounds        MembershipBounds
	Features                ReceivePackFeatures
	Limits                  ReceivePackLimits
	UnpackLimit             int
	RequireAtomic           bool
	NamePolicy              NamePolicy
	TargetKindRule          reference.TargetKindRule
	CreationBaseline        CreationBaselineResolver
	SignatureFormats        []signature.Format
	SignatureVerifier       signature.Verifier
	Nonce                   PushCertNonceOptions
	NoncePolicy             NoncePolicy
	Verdict                 PushVerdict
	PreCommitHook           PreCommitPolicyHook
	TakeoverSelectors       []TakeoverSelector
	Takeover                PushTakeover
	FallThroughHook         FallThroughUpdateHook
	Notifier                PushNotifier
	Committer               opt.Val[object.Identity]
	Events                  EventSink
}

// DefaultReceivePackOptions returns standard [ReceivePackOptions] with
// [IDPolicyWithinView], [ProofPolicyExact], [DefaultMembershipBounds],
// [DefaultReceivePackFeatures], [DefaultReceivePackLimits], and
// [DefaultTargetKindRule] (`UnpackLimit: 0`, publishing non-empty packs directly
// via [pack.IndexedPackPublisher] when available).
func DefaultReceivePackOptions() ReceivePackOptions {
	return ReceivePackOptions{
		IDPolicy:         IDPolicyWithinView,
		ProofPolicy:      ProofPolicyExact,
		MembershipBounds: DefaultMembershipBounds(),
		Features:         DefaultReceivePackFeatures(),
		Limits:           DefaultReceivePackLimits(),
		TargetKindRule:   DefaultTargetKindRule,
	}
}

// ReceivePackRecord is the immutable host record returned on every completion
// or failure of [ServeReceivePack].
type ReceivePackRecord struct {
	Version                  ProtocolVersion
	HasVersion               bool
	Kind                     ConversationKind
	AuthenticatedUser        string
	PeerAddress              string
	RepositoryPath           string
	Phase                    string
	Empty                    bool
	ClientRequestedAtomic    bool
	ServerMandatedAtomic     bool
	EffectiveAtomic          bool
	PushOptionsNegotiated    bool
	PushOptions              []string
	AdvertisedRefs           []ServedRef
	AdvertisedExtraHaves     []object.ID
	IssuedNonce              string
	Certificate              CertificateEvidence
	IDPolicy                 IDPolicy
	ProofPolicy              ProofPolicy
	MembershipVisitsConsumed int64
	MembershipRecords        []ObjectMembershipRecord
	ReceivedEntries          []ArrivedEntrySummary
	ExternalBaseIDs          []object.ID
	PackBytesConsumed        uint64
	PackChecksum             object.ID
	VerdictInvoked           bool
	ObjectsPublished         bool
	PublishedViaPack         bool
	PublishedPackName        string
	ShallowUpdated           bool
	PreviousShallow          []object.ID
	CurrentShallow           []object.ID
	Commands                 []PushCommandOutcome
	NotificationInvoked      bool
	NotificationErr          error
	ReportNegotiated         bool
	ReportCompleted          bool
	ReportDeliveryErr        error
	QuarantineCleanupErr     error
}

// NewReceivePackHandler adapts opts into a [ServiceHandler] for
// [ServeHTTPRequest], [ServeGitTCP], and [ServeSSH].
func NewReceivePackHandler(opts ReceivePackOptions) ServiceHandler {
	return ServiceHandlerFunc(func(ctx context.Context, req ServiceServerRequest, streams *ServiceStreams) error {
		if req.Service != ServiceReceivePack {
			return NewCarrierFailureError("server", req.Kind, "dispatch", req.RepositoryPath, fmt.Sprintf("NewReceivePackHandler cannot serve %q", req.Service), nil)
		}
		if streams == nil {
			return NewCarrierFailureError("server", req.Kind, "dispatch", req.RepositoryPath, "nil ServiceStreams", nil)
		}
		callOpts := opts
		if callOpts.Events == nil && streams.Events != nil {
			callOpts.Events = streams.Events
		}
		if callOpts.Nonce.Identity == "" && req.RepositoryPath != "" {
			callOpts.Nonce.Identity = req.RepositoryPath
		}
		ver := req.Version
		if ver == ProtocolV0 && len(req.ExtraParameters) > 0 {
			ver = SelectServerVersion(ServiceReceivePack, req.ExtraParameters)
		}
		rec, err := ServeReceivePack(ctx, ServerExchange{
			Kind:              req.Kind,
			AdvertiseOnly:     req.AdvertiseOnly,
			Version:           opt.Of(ver),
			ExtraParameters:   slices.Clone(req.ExtraParameters),
			AuthenticatedUser: req.AuthenticatedUser,
			PeerAddress:       req.PeerAddress,
			RepositoryPath:    req.RepositoryPath,
			Reader:            streams.Reader,
			Writer:            streams.Writer,
		}, callOpts)
		if errors.Is(err, ErrPushRejected) {
			if !rec.ReportNegotiated || rec.ReportCompleted {
				return nil
			}
			if rec.ReportDeliveryErr != nil {
				return rec.ReportDeliveryErr
			}
		}
		return err
	})
}

// NewReceivePackStatelessHandler adapts opts into a [StatelessRoundHandler] for
// [NewInMemoryStateless].
func NewReceivePackStatelessHandler(opts ReceivePackOptions, extraParams ...string) StatelessRoundHandler {
	clonedExtras := slices.Clone(extraParams)
	return StatelessRoundHandlerFunc(func(ctx context.Context, advertise bool, req io.Reader, resp io.Writer) error {
		rec, err := ServeReceivePack(ctx, ServerExchange{
			Kind:            ConversationStateless,
			AdvertiseOnly:   advertise,
			ExtraParameters: slices.Clone(clonedExtras),
			Reader:          req,
			Writer:          resp,
		}, opts)
		if errors.Is(err, ErrPushRejected) {
			if !rec.ReportNegotiated || rec.ReportCompleted {
				return nil
			}
			if rec.ReportDeliveryErr != nil {
				return rec.ReportDeliveryErr
			}
		}
		return err
	})
}

func preflightReceivePack(ex ServerExchange, opts ReceivePackOptions) (object.Format, ProtocolVersion, error) {
	// 1. Locally detectable format mismatch FIRST.
	var resolvedFmt object.Format
	storageFmt, compatFmt, isTranslating := detectStorageAndCompatFormat(opts.Objects)
	if storageFmt.Valid() {
		resolvedFmt = storageFmt
	}
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
				Service: ServiceReceivePack,
				Field:   "Format",
				Reason:  fmt.Sprintf("invalid object format %v", opts.Format),
			}
		}
		if isTranslating && opts.Format == compatFmt {
			return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
				Expected: storageFmt,
				Actual:   opts.Format,
			}
		}
		if resolvedFmt.Valid() && opts.Format != resolvedFmt {
			return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
				Expected: resolvedFmt,
				Actual:   opts.Format,
			}
		}
		resolvedFmt = opts.Format
	}
	if opts.Persister != nil {
		if pf, ok := object.UnwrapAs[object.Formatter](opts.Persister); ok && pf.Format().Valid() {
			if resolvedFmt.Valid() && pf.Format() != resolvedFmt {
				return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
					Expected: resolvedFmt,
					Actual:   pf.Format(),
				}
			}
			resolvedFmt = pf.Format()
		}
	}
	if opts.Publisher != nil {
		if pubf, ok := object.UnwrapAs[object.Formatter](opts.Publisher); ok && pubf.Format().Valid() {
			if resolvedFmt.Valid() && pubf.Format() != resolvedFmt {
				return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
					Expected: resolvedFmt,
					Actual:   pubf.Format(),
				}
			}
			resolvedFmt = pubf.Format()
		}
	}
	if opts.References != nil {
		if rf, ok := reference.UnwrapAs[object.Formatter](opts.References); ok && rf.Format().Valid() {
			if resolvedFmt.Valid() && rf.Format() != resolvedFmt {
				return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
					Expected: resolvedFmt,
					Actual:   rf.Format(),
				}
			}
			resolvedFmt = rf.Format()
		}
	}
	if opts.AllReferences != nil {
		if af, ok := reference.UnwrapAs[object.Formatter](opts.AllReferences); ok && af.Format().Valid() {
			if resolvedFmt.Valid() && af.Format() != resolvedFmt {
				return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
					Expected: resolvedFmt,
					Actual:   af.Format(),
				}
			}
			resolvedFmt = af.Format()
		}
	}
	if opts.Updater != nil {
		if uf, ok := reference.UnwrapAs[object.Formatter](opts.Updater); ok && uf.Format().Valid() {
			if resolvedFmt.Valid() && uf.Format() != resolvedFmt {
				return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
					Expected: resolvedFmt,
					Actual:   uf.Format(),
				}
			}
			resolvedFmt = uf.Format()
		}
	}

	// 2. Locally detectable invalid serving policy SECOND.
	if !resolvedFmt.Valid() {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Format",
			Reason:  "unable to determine valid repository object format",
		}
	}
	if opts.Objects == nil {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Objects",
			Reason:  "nil object.Reader",
		}
	}
	if fn, ok := opts.Publisher.(pack.IndexedPackPublisherFunc); ok && fn == nil {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Publisher",
			Reason:  "typed-nil IndexedPackPublisherFunc",
		}
	}
	if fn, ok := opts.QuarantineOpener.(QuarantineOpenerFunc); ok && fn == nil {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "QuarantineOpener",
			Reason:  "typed-nil QuarantineOpenerFunc",
		}
	}
	if fn, ok := opts.Takeover.(PushTakeoverFunc); ok && fn == nil {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Takeover",
			Reason:  "typed-nil PushTakeoverFunc",
		}
	}
	if fn, ok := opts.MembershipProvider.(MembershipProviderFunc); ok && fn == nil {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "MembershipProvider",
			Reason:  "typed-nil MembershipProviderFunc",
		}
	}
	if fn, ok := opts.ReachabilityAccelerator.(revision.ObjectReachabilityAcceleratorFunc); ok && fn == nil {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "ReachabilityAccelerator",
			Reason:  "typed-nil ObjectReachabilityAcceleratorFunc",
		}
	}
	if !ex.AdvertiseOnly && opts.Persister == nil && (opts.Publisher == nil || opts.UnpackLimit > 1) {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Persister",
			Reason:  "nil object.Persister (required unless Publisher is configured with UnpackLimit <= 1)",
		}
	}
	if opts.References == nil {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "References",
			Reason:  "nil ReferenceSource",
		}
	}
	if !ex.AdvertiseOnly && opts.Updater == nil {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Updater",
			Reason:  "nil reference.Updater",
		}
	}
	if !ex.Kind.Valid() || ex.Kind == ConversationUnknown {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Exchange.Kind",
			Reason:  "ServerExchange.Kind must be ConversationStream or ConversationStateless",
		}
	}
	if ex.Writer == nil || (!ex.AdvertiseOnly && ex.Reader == nil) {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Exchange",
			Reason:  "nil ServerExchange Reader or Writer",
		}
	}

	ver, hasExVer := ex.Version.Get()
	if !hasExVer {
		ver = SelectServerVersion(ServiceReceivePack, ex.ExtraParameters)
	} else if !ver.Valid() || ver == ProtocolV2 {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Exchange.Version",
			Value:   ver.String(),
			Reason:  "receive-pack supports only protocol versions 0 and 1",
		}
	}

	if !opts.IDPolicy.Valid() {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "IDPolicy",
			Value:   opts.IDPolicy.String(),
			Reason:  "unknown IDPolicy value",
		}
	}
	if !opts.ProofPolicy.Valid() {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "ProofPolicy",
			Value:   opts.ProofPolicy.String(),
			Reason:  "unknown ProofPolicy value",
		}
	}
	if opts.MembershipBounds.MaxVisitedObjects < 0 {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "MembershipBounds.MaxVisitedObjects",
			Reason:  "negative MaxVisitedObjects",
		}
	}
	if opts.UnpackLimit < 0 {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "UnpackLimit",
			Value:   strconv.Itoa(opts.UnpackLimit),
			Reason:  "negative UnpackLimit",
		}
	}
	if opts.Nonce.SlopSeconds < 0 {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.SlopSeconds",
			Value:   strconv.FormatInt(opts.Nonce.SlopSeconds, 10),
			Reason:  "negative permitted nonce slop",
		}
	}
	if fn, ok := opts.Nonce.Clock.(object.ClockFunc); ok && fn == nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Clock",
			Reason:  "nil object.ClockFunc",
		}
	}
	if fn, ok := opts.Nonce.Codec.(NonceCodecFunc); ok && fn == nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Codec",
			Reason:  "nil NonceCodecFunc",
		}
	}
	if strings.ContainsAny(opts.Nonce.Identity, "\x00\n") {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Identity",
			Reason:  "push-cert repository identity must not contain NUL or LF",
		}
	}
	if opts.Nonce.IssuedNonce != "" {
		if err := ValidatePushCertNonce(opts.Nonce.IssuedNonce, pktline.DirectionWrite, ServiceReceivePack, ver, "advertisement"); err != nil {
			return object.FormatUnset, ver, &InvalidServingPolicyError{
				Service: ServiceReceivePack,
				Field:   "Nonce.IssuedNonce",
				Value:   opts.Nonce.IssuedNonce,
				Reason:  err.Error(),
				Cause:   err,
			}
		}
	}
	if opts.Limits.MaxCommands < 0 || opts.Limits.MaxPushOptions < 0 || opts.Limits.MaxPushOptionBytes < 0 || opts.Limits.MaxCertificateBytes < 0 || opts.Limits.MaxShallowIDs < 0 {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Limits",
			Reason:  "negative receive-pack serving limit",
		}
	}
	if err := ValidateWireLimits(opts.Limits.Wire, pktline.DirectionRead, ServiceReceivePack, opt.Of(ver), "preflight"); err != nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Limits.Wire",
			Reason:  err.Error(),
			Cause:   err,
		}
	}
	if len(opts.SignatureFormats) > 0 {
		if err := signature.ValidateFormats(opts.SignatureFormats...); err != nil {
			return object.FormatUnset, ver, &InvalidServingPolicyError{
				Service: ServiceReceivePack,
				Field:   "SignatureFormats",
				Reason:  err.Error(),
				Cause:   err,
			}
		}
	}
	if len(opts.TakeoverSelectors) > 0 && opts.Takeover == nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Takeover",
			Reason:  "TakeoverSelectors configured without PushTakeover implementation",
		}
	}
	return resolvedFmt, ver, nil
}

func buildReceiveCapabilities(
	format object.Format,
	opts ReceivePackOptions,
	issuedNonce string,
) CapabilityList {
	var caps CapabilityList
	caps.Add("report-status")
	if opts.Features.ReportStatusV2 {
		caps.Add("report-status-v2")
	}
	if opts.Features.DeleteRefs {
		caps.Add("delete-refs")
	}
	caps.Add("side-band-64k")
	if opts.Features.Quiet {
		caps.Add("quiet")
	}
	if opts.Features.Atomic {
		caps.Add("atomic")
	}
	caps.Add("ofs-delta")
	if opts.Features.PushOptions {
		caps.Add("push-options")
	}
	if issuedNonce != "" {
		caps.AddValue("push-cert", issuedNonce)
	}
	if opts.Features.SessionID != "" {
		caps.AddValue("session-id", opts.Features.SessionID)
	}
	if format == object.SHA256 {
		caps.AddValue("object-format", "sha256")
	} else if opts.Features.AdvertiseSHA1ObjectFormat {
		caps.AddValue("object-format", "sha1")
	}
	if opts.Features.Agent != "" {
		caps.AddValue("agent", opts.Features.Agent)
	}
	return caps
}

func redactPushClientReason(reason string, cause error) string {
	if cause != nil {
		if errors.Is(cause, ErrNameRefused) || errors.Is(cause, ErrVerdictRejected) || errors.Is(cause, ErrPushHookRefused) || errors.Is(cause, ErrNonceBad) {
			return sanitizeStatusReason(cmp.Or(reason, "refused by policy"))
		}
		if errors.Is(cause, ErrOutsideView) {
			return "missing necessary objects"
		}
		if isCheckedOutBranchError(cause) {
			return "branch is currently checked out"
		}
		if isRefBatchRejectionError(cause) {
			return "failed to update ref"
		}
		if errors.Is(cause, reference.ErrOutcomeUnknown) || errors.Is(cause, object.ErrOutcomeUnknown) {
			return "outcome unknown"
		}
	}
	if reason == "" {
		return "failed"
	}
	return sanitizeStatusReason(reason)
}

func sanitizeStatusReason(s string) string {
	clean := strings.Map(func(r rune) rune {
		if r == 0 || r == '\r' || r == '\n' {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
	if clean == "" {
		return "failed"
	}
	return clean
}

// ServeReceivePack executes one server-side git-receive-pack operation
// (advertisement, continuous push, or stateless push round) over ex and opts,
// enforcing quarantine staging, thin-base and link authority, certificate and
// HMAC-nonce verification, host verdict and pre-commit policy hooks,
// [pack.IndexedPackPublisher] or [object.Persister] promotion, proc-receive
// takeover, atomic or per-group reference updates, post-hooks, and redacted
// status reporting.
func ServeReceivePack(ctx context.Context, ex ServerExchange, opts ReceivePackOptions) (rec ReceivePackRecord, retErr error) {
	if ctx == nil {
		panic("transport: nil context.Context in ServeReceivePack is misuse")
	}
	defer func() {
		if ex.Closer != nil {
			_ = ex.Closer.Close()
		}
	}()

	rec.Kind = ex.Kind
	rec.AuthenticatedUser = ex.AuthenticatedUser
	rec.PeerAddress = ex.PeerAddress
	rec.RepositoryPath = ex.RepositoryPath
	effIDPolicy := cmp.Or(opts.IDPolicy, IDPolicyWithinView)
	rec.IDPolicy = effIDPolicy
	rec.ProofPolicy = opts.ProofPolicy
	hasPreCommitHook := opts.PreCommitHook != nil
	if fn, ok := opts.PreCommitHook.(PreCommitPolicyHookFunc); ok && fn == nil {
		hasPreCommitHook = false
	}
	rec.ServerMandatedAtomic = opts.RequireAtomic || hasPreCommitHook

	// 1. Preflight format mismatch -> invalid serving policy -> cancellation.
	format, ver, err := preflightReceivePack(ex, opts)
	if err != nil {
		rec.Version = ver
		rec.HasVersion = ex.Version.IsSet() || ver != ProtocolV0
		rec.Phase = "preflight"
		return rec, err
	}
	opts.IDPolicy = effIDPolicy
	rec.Version = ver
	rec.HasVersion = true
	if err := ctx.Err(); err != nil {
		rec.Phase = "preflight"
		return rec, err
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	objs := opts.Objects
	if opts.GraphAccelerator != nil || opts.ReachabilityAccelerator != nil {
		objs = wrapReaderWithAccelerators(objs, opts.GraphAccelerator, opts.ReachabilityAccelerator, nil)
	}
	if _, hasPS := object.UnwrapAs[promisor.Source](objs); hasPS {
		if _, hasPC := object.UnwrapAs[promisor.Checker](objs); !hasPC {
			objs = promisor.NewClassifierReader(objs)
		}
	}
	baseUnlockedObjs := objs

	var repoShallow []object.ID
	if opts.Shallow != nil {
		shIDs, sErr := opts.Shallow.ShallowBoundary(noFetchCtx)
		if sErr != nil {
			rec.Phase = "shallow-source"
			return rec, sErr
		}
		repoShallow = object.NormalizeIDSet(shIDs)
	} else if ss, ok := object.UnwrapAs[shallow.Source](objs); ok {
		shIDs, sErr := ss.ShallowBoundary(noFetchCtx)
		if sErr != nil {
			rec.Phase = "shallow-source"
			return rec, sErr
		}
		repoShallow = object.NormalizeIDSet(shIDs)
	}
	rec.PreviousShallow = slices.Clone(repoShallow)
	rec.CurrentShallow = slices.Clone(repoShallow)
	if len(repoShallow) > 0 {
		if _, active := object.UnwrapAs[shallow.ActiveSource](objs); !active {
			objs = shallow.WithBoundaries(objs, repoShallow)
		}
	}

	// Compute or validate issued push-cert nonce when configured.
	issuedNonce := opts.Nonce.IssuedNonce
	if issuedNonce == "" && len(opts.Nonce.Secret) > 0 {
		var now time.Time
		if opts.Nonce.Clock != nil {
			now = opts.Nonce.Clock.Now()
		}
		ts := now.Unix()
		if now.IsZero() {
			ts = time.Now().Unix()
		}
		var nErr error
		issuedNonce, nErr = issuePushCertNonceWithCodec(opts.Nonce.Codec, format, opts.Nonce.Identity, opts.Nonce.Secret, ts)
		if nErr != nil {
			rec.Phase = "preflight"
			return rec, nErr
		}
	}
	rec.IssuedNonce = issuedNonce
	challengeAdvertised := issuedNonce != ""

	// 2. Snapshot ServedView WITHOUT tag peeling or out-of-view .have entries.
	view, vErr := SnapshotServedView(noFetchCtx, format, opts.References, nil, false, nil)
	if vErr != nil {
		rec.Phase = "view"
		return rec, vErr
	}
	advCaps := buildReceiveCapabilities(format, opts, issuedNonce)

	// Prepare exact membership evaluator (push membership uses ProofPolicyExact
	// within one aggregate budget unless ProofPolicyIndexedOnly was explicitly chosen).
	memEval := newMembershipEvaluator(
		ServiceReceivePack,
		ver,
		true,
		objs,
		view,
		opts.ProofPolicy,
		opts.MembershipBounds,
		opts.MembershipProvider,
		opts.ReachabilityAccelerator,
	)
	syncMem := func() {
		rec.MembershipVisitsConsumed = memEval.visitedUsed
		rec.MembershipRecords = slices.Clone(memEval.records)
	}

	pw, wErr := NewProtocolWriter(ex.Writer, ServiceReceivePack, opt.Of(ver), "advertisement", opts.Limits.Wire)
	if wErr != nil {
		rec.Phase = "init"
		return rec, wErr
	}

	if ex.Kind == ConversationStream || ex.AdvertiseOnly {
		rec.Phase = "advertisement"
		var advRefs []AdvertisedRef
		var listed []ServedRef
		for _, sr := range view.entries {
			if sr.Unborn || sr.Name.String() == "HEAD" {
				continue
			}
			listed = append(listed, sr)
			advRefs = append(advRefs, AdvertisedRef{
				Name: sr.Name,
				ID:   sr.ID,
			})
		}
		var advShallow []object.ID
		for _, sid := range repoShallow {
			if opts.IDPolicy == IDPolicyAnythingInStore {
				sObj, oErr := objs.Object(noFetchCtx, sid)
				if oErr == nil && sObj.Kind() == object.KindCommit {
					advShallow = append(advShallow, sid)
				}
				continue
			}
			sObj, disp, eErr := memEval.evaluateUniform(noFetchCtx, "advertise-shallow", sid, IDPolicyWithinView)
			if eErr != nil {
				syncMem()
				return rec, eErr
			}
			if disp.Admitted() && sObj != nil && sObj.Kind() == object.KindCommit {
				advShallow = append(advShallow, sid)
			}
		}
		syncMem()
		rec.AdvertisedRefs = listed
		if err := WriteV0Advertisement(noFetchCtx, pw, V0Advertisement{
			Version:      ver,
			Service:      ServiceReceivePack,
			Format:       format,
			Capabilities: advCaps,
			Refs:         advRefs,
			Shallow:      advShallow,
		}, opts.Limits.Wire); err != nil {
			return rec, err
		}
		if ex.AdvertiseOnly {
			return rec, nil
		}
	}

	// 3. Read bounded push request (commands or push-cert + optional push-options).
	rec.Phase = "commands"
	pr, rErr := NewProtocolReader(ex.Reader, ServiceReceivePack, opt.Of(ver), "push-commands", opts.Limits.Wire)
	if rErr != nil {
		return rec, rErr
	}
	sigFormats := opts.SignatureFormats
	if len(sigFormats) == 0 {
		sigFormats = signature.DefaultFormats()
	}

	pushReq, pErr := ReadPushRequest(noFetchCtx, pr, advCaps, format, sigFormats, ver, opts.Limits.Wire)
	if pErr != nil {
		return rec, pErr
	}
	if pushReq.Empty {
		rec.Empty = true
		rec.Phase = "empty"
		return rec, nil
	}

	rawCommands := pushReq.Commands
	if pushReq.Certificate != nil {
		rawCommands = pushReq.Certificate.Commands()
	}
	rec.ClientRequestedAtomic = pushReq.Features.Atomic
	rec.EffectiveAtomic = rec.ClientRequestedAtomic || rec.ServerMandatedAtomic
	rec.PushOptionsNegotiated = pushReq.Features.PushOptions
	rec.PushOptions = slices.Clone(pushReq.PushOptions)
	rec.ReportNegotiated = pushReq.Features.ReportStatus || pushReq.Features.ReportStatusV2

	// Enforce command, option, shallow, and certificate bounds BEFORE
	// receipt/verdict.
	if len(rawCommands) > opts.Limits.MaxCommands {
		return rec, &ProtocolError{
			Service:    ServiceReceivePack,
			Version:    ver,
			HasVersion: true,
			Phase:      "commands",
			Direction:  pktline.DirectionRead,
			Field:      "commands",
			Limit:      LimitCommandRecords,
			Bound:      int64(opts.Limits.MaxCommands),
			Observed:   int64(len(rawCommands)),
			Reason:     "push command count exceeds MaxCommands",
		}
	}
	if len(pushReq.Shallow) > opts.Limits.MaxShallowIDs {
		return rec, &ProtocolError{
			Service:    ServiceReceivePack,
			Version:    ver,
			HasVersion: true,
			Phase:      "commands",
			Direction:  pktline.DirectionRead,
			Field:      "shallow",
			Limit:      LimitShallowRecords,
			Bound:      int64(opts.Limits.MaxShallowIDs),
			Observed:   int64(len(pushReq.Shallow)),
			Reason:     "push shallow declaration count exceeds MaxShallowIDs",
		}
	}
	if len(pushReq.PushOptions) > opts.Limits.MaxPushOptions {
		return rec, &ProtocolError{
			Service:    ServiceReceivePack,
			Version:    ver,
			HasVersion: true,
			Phase:      "push-options",
			Direction:  pktline.DirectionRead,
			Field:      "push-options",
			Limit:      LimitOptionRecords,
			Bound:      int64(opts.Limits.MaxPushOptions),
			Observed:   int64(len(pushReq.PushOptions)),
			Reason:     "push-option count exceeds MaxPushOptions",
		}
	}
	totalOptBytes := 0
	for _, opt := range pushReq.PushOptions {
		totalOptBytes += len(opt)
		if totalOptBytes > opts.Limits.MaxPushOptionBytes {
			return rec, &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "push-options",
				Direction:  pktline.DirectionRead,
				Field:      "push-options",
				Limit:      LimitTotalBytes,
				Bound:      int64(opts.Limits.MaxPushOptionBytes),
				Observed:   int64(totalOptBytes),
				Reason:     "push-options byte length exceeds MaxPushOptionBytes",
			}
		}
	}
	if pushReq.Certificate != nil {
		certLen := len(pushReq.Certificate.WireBytes())
		if certLen > opts.Limits.MaxCertificateBytes {
			return rec, &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "push-cert",
				Direction:  pktline.DirectionRead,
				Field:      "push-cert",
				Limit:      LimitCertificateBytes,
				Bound:      int64(opts.Limits.MaxCertificateBytes),
				Observed:   int64(certLen),
				Reason:     "push certificate exceeds MaxCertificateBytes",
			}
		}
	}
	// Reject any command with both Old and New null.
	for _, cmd := range rawCommands {
		if cmd.Old.IsNull() && cmd.New.IsNull() {
			return rec, &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "commands",
				Direction:  pktline.DirectionRead,
				Field:      "command",
				Reason:     fmt.Sprintf("push command for %q has both old and new null OIDs", cmd.Ref),
			}
		}
	}

	// Sideband-2 helper when side-band-64k was negotiated and !Quiet!
	var sbMux *pktline.SidebandMux
	if pushReq.Features.SideBand64k {
		sbMux, _ = pktline.NewSidebandMux(pw, pktline.Sideband64k)
	}
	sendBand2 := Band2WriterFunc(func(msg []byte) {
		if sbMux != nil && !pushReq.Features.Quiet && len(msg) > 0 {
			_, _ = sbMux.WriteBand(noFetchCtx, pktline.BandProgress, msg)
		}
	})

	sendUnpackFailReport := func(unpackMsg string, cmdReason string) {
		if !pushReq.Features.ReportStatus && !pushReq.Features.ReportStatusV2 {
			return
		}
		rep := PushReport{
			UnpackStatus: sanitizeStatusReason(unpackMsg),
			Commands:     make([]CommandStatusReport, len(rawCommands)),
		}
		for i, c := range rawCommands {
			rep.Commands[i] = CommandStatusReport{
				Ref:    c.Ref,
				OK:     false,
				Reason: sanitizeStatusReason(cmdReason),
			}
		}
		if wErr := WritePushReport(noFetchCtx, pw, format, rep, pushReq.Features.ReportStatusV2, pushReq.Features.SideBand64k, ver, opts.Limits.Wire); wErr == nil {
			rec.ReportCompleted = true
		} else {
			rec.ReportDeliveryErr = wErr
		}
	}

	// 4. Open private quarantine and receive pack (when pushReq.NeedsPack is true)
	// with thin-base authority and mandatory link/type checks.
	var customQuarantine *QuarantineSession
	var indexedQuarantine *pack.IndexedPack
	var completedPackBytes []byte
	var completedFixedThinDest pack.RandomAccessStorage
	var completedFixedThinSize int64
	var completedIdxEntries []pack.IndexEntry
	var completedPackChecksum object.ID
	verdictReaderClosed := &atomic.Bool{}

	cleanupQuarantine := func() {
		verdictReaderClosed.Store(true)
		if indexedQuarantine != nil {
			_ = indexedQuarantine.Close()
			indexedQuarantine = nil
		}
		if customQuarantine != nil {
			if dErr := customQuarantine.Discard.Cleanup(); dErr != nil && rec.QuarantineCleanupErr == nil {
				rec.QuarantineCleanupErr = dErr
			}
			customQuarantine = nil
		}
	}
	defer cleanupQuarantine()

	if opts.QuarantineOpener != nil {
		qs, qErr := opts.QuarantineOpener.OpenQuarantine(noFetchCtx, format)
		if qErr != nil {
			rec.Phase = "quarantine"
			return rec, qErr
		}
		customQuarantine = &qs
	}

	arrivedIDSet := make(map[object.ID]bool)
	var arrivedDistinctIDs []object.ID
	var stageReader object.Reader

	if pushReq.NeedsPack() {
		rec.Phase = "receipt"
		var baseInconclusiveErr error
		baseAdmitter := pack.BaseAdmitterFunc(func(bCtx context.Context, baseID object.ID) (bool, error) {
			if opts.IDPolicy == IDPolicyAnythingInStore {
				_, oErr := objs.Object(bCtx, baseID)
				if oErr == nil {
					memEval.record("thin-base", baseID, ProofAdmittedStorePresent, false)
					return true, nil
				}
				if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
					memEval.record("thin-base", baseID, ProofAbsent, false)
					return false, nil
				}
				return false, oErr
			}
			_, disp, eErr := memEval.evaluateUniform(bCtx, "thin-base", baseID, IDPolicyWithinView)
			if eErr != nil {
				return false, eErr
			}
			if disp == ProofInconclusive {
				baseInconclusiveErr = &MembershipUnavailableError{
					Service:     ServiceReceivePack,
					Version:     ver,
					HasVersion:  true,
					Phase:       "receipt",
					ID:          baseID,
					ProofPolicy: opts.ProofPolicy.String(),
					Bound:       opts.MembershipBounds.MaxVisitedObjects,
					Observed:    memEval.visitedUsed,
					Reason:      "external delta base membership proof inconclusive",
				}
				return false, baseInconclusiveErr
			}
			return disp.Admitted(), nil
		})

		var quarantinePersister object.Persister
		var quarantineBacking pack.BackingStorage
		var quarantineFixedDest pack.RandomAccessStorage
		if customQuarantine != nil {
			quarantinePersister = customQuarantine.Store
			quarantineBacking = customQuarantine.Backing
			quarantineFixedDest = customQuarantine.FixedThinDest
		}
		ingRes, ingErr := ingestBoundedTransportPack(
			noFetchCtx,
			format,
			ex.Reader,
			pack.IngestOptions{
				Store:                 quarantinePersister,
				BaseSource:            objs,
				Backing:               quarantineBacking,
				FixedThinDest:         quarantineFixedDest,
				AllowThin:             true,
				FixThin:               true,
				ExternalBaseAdmission: baseAdmitter,
			},
			opts.Limits.MaxPackBytes,
			opts.Limits.MaxWholeObjectBytes,
			opts.Limits.MaxDeltaResultBytes,
			opts.Limits.MaxDeltaChainDepth,
			opts.Limits.MaxWorkspaceBytes,
		)
		syncMem()
		if ingErr != nil {
			if baseInconclusiveErr != nil {
				sendUnpackFailReport("index-pack abnormal exit", "unpacker error")
				return rec, baseInconclusiveErr
			}
			sendUnpackFailReport("index-pack abnormal exit", "unpacker error")
			return rec, ingErr
		}

		rec.PackBytesConsumed = ingRes.ConsumedBytes
		rec.PackChecksum = ingRes.PackChecksum
		rec.ExternalBaseIDs = slices.Clone(ingRes.ExternalBaseIDs)
		wireEntryCount := max(0, len(ingRes.Entries)-len(ingRes.ExternalBaseIDs))
		wireEntries := ingRes.Entries[:wireEntryCount]
		rec.ReceivedEntries = make([]ArrivedEntrySummary, len(wireEntries))
		for i, e := range wireEntries {
			rec.ReceivedEntries[i] = ArrivedEntrySummary{
				Index:        e.Index,
				ID:           e.ID,
				Kind:         e.Kind,
				Offset:       e.Offset,
				EncodedBytes: e.EncodedBytes,
				Size:         e.Size,
			}
			if !arrivedIDSet[e.ID] {
				arrivedIDSet[e.ID] = true
				arrivedDistinctIDs = append(arrivedDistinctIDs, e.ID)
			}
		}
		completedIdxEntries = make([]pack.IndexEntry, len(ingRes.Entries))
		for i, e := range ingRes.Entries {
			completedIdxEntries[i] = pack.IndexEntry{
				ID:       e.ID,
				Offset:   e.Offset,
				CRC32:    e.CRC32,
				HasCRC32: true,
			}
		}

		completedPackBytes = ingRes.FixedThinPack
		completedFixedThinDest = quarantineFixedDest
		completedFixedThinSize = int64(ingRes.FixedThinSize)
		completedPackChecksum = ingRes.PackChecksum

		if customQuarantine != nil && customQuarantine.Store != nil {
			stageReader = customQuarantine.Store
		} else if (completedFixedThinDest != nil && completedFixedThinSize > 0) || len(completedPackBytes) > 0 {
			idxBytes, idxErr := pack.EncodeIndexV2(format, completedIdxEntries, completedPackChecksum)
			if idxErr != nil {
				sendUnpackFailReport("index-pack abnormal exit", "unpacker error")
				return rec, idxErr
			}
			idxView, vIdxErr := pack.OpenIndexView(format, idxBytes)
			if vIdxErr != nil {
				sendUnpackFailReport("index-pack abnormal exit", "unpacker error")
				return rec, vIdxErr
			}
			ipOpts := pack.DefaultIndexedPackOptions()
			ipOpts.ExternalBaseReader = objs
			var packRA io.ReaderAt
			var packLen int64
			if completedFixedThinDest != nil && completedFixedThinSize > 0 {
				packRA = completedFixedThinDest
				packLen = completedFixedThinSize
			} else {
				packRA = bytes.NewReader(completedPackBytes)
				packLen = int64(len(completedPackBytes))
			}
			ip, ipErr := pack.OpenIndexedPack(packRA, packLen, idxView, ipOpts)
			if ipErr != nil {
				sendUnpackFailReport("index-pack abnormal exit", "unpacker error")
				return rec, ipErr
			}
			indexedQuarantine = ip
			stageReader = ip
		}
	}

	rawComposite := &quarantineCompositeReader{
		format: format,
		stage:  stageReader,
		base:   objs,
		closed: verdictReaderClosed,
	}

	// 5. Evaluate client shallow declarations after receipt so newly received
	// commits count as present and admitted.
	admittedPushShallow := make(map[object.ID]bool)
	var admittedPushShallowList []object.ID
	for _, sid := range pushReq.Shallow {
		if admittedPushShallow[sid] {
			continue
		}
		if arrivedIDSet[sid] {
			sObj, sErr := rawComposite.Object(noFetchCtx, sid)
			if sErr != nil {
				return rec, sErr
			}
			if sObj.Kind() != object.KindCommit {
				sendUnpackFailReport("invalid shallow object", "unpacker error")
				return rec, &ProtocolError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "shallow",
					Direction:  pktline.DirectionRead,
					Field:      "shallow",
					Reason:     fmt.Sprintf("shallow declaration %s has kind %s, expected commit", sid, sObj.Kind()),
				}
			}
			admittedPushShallow[sid] = true
			admittedPushShallowList = append(admittedPushShallowList, sid)
			continue
		}
		var sObj object.Object
		var disp ProofDisposition
		if opts.IDPolicy == IDPolicyAnythingInStore {
			var oErr error
			sObj, oErr = objs.Object(noFetchCtx, sid)
			if oErr == nil {
				disp = memEval.record("shallow", sid, ProofAdmittedStorePresent, false)
			} else if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				disp = memEval.record("shallow", sid, ProofAbsent, false)
			} else {
				syncMem()
				return rec, oErr
			}
		} else {
			var eErr error
			sObj, disp, eErr = memEval.evaluateUniform(noFetchCtx, "shallow", sid, IDPolicyWithinView)
			if eErr != nil {
				syncMem()
				return rec, eErr
			}
		}
		if !disp.Admitted() {
			continue
		}
		if sObj.Kind() != object.KindCommit {
			syncMem()
			sendUnpackFailReport("invalid shallow object", "unpacker error")
			return rec, &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "shallow",
				Direction:  pktline.DirectionRead,
				Field:      "shallow",
				Reason:     fmt.Sprintf("shallow declaration %s has kind %s, expected commit", sid, sObj.Kind()),
			}
		}
		admittedPushShallow[sid] = true
		admittedPushShallowList = append(admittedPushShallowList, sid)
	}
	syncMem()

	// 6. Mandatory link, type, and link-authority checks over EVERY entry
	// physically represented in the pushed pack.
	var newShallowBoundariesNeeded []object.ID
	if len(rec.ReceivedEntries) > 0 {
		rec.Phase = "links"
		checkedEntry := make(map[object.ID]bool, len(rec.ReceivedEntries))
		for _, ent := range rec.ReceivedEntries {
			if checkedEntry[ent.ID] {
				continue
			}
			checkedEntry[ent.ID] = true

			missingParents, linkErr := verifyReceivedObjectLinks(
				noFetchCtx, ent.ID, ent.Kind, rawComposite, objs, arrivedIDSet, admittedPushShallow, opts.IDPolicy, memEval, ver,
			)
			syncMem()
			if linkErr != nil {
				sendUnpackFailReport("missing necessary objects", "unpacker error")
				return rec, linkErr
			}
			if len(missingParents) > 0 {
				// This arrived commit is in admittedPushShallow and omits parent(s):
				// if it is not already in repoShallow, it requires a new repository shallow boundary!
				if !slices.Contains(repoShallow, ent.ID) {
					newShallowBoundariesNeeded = append(newShallowBoundariesNeeded, ent.ID)
				}
			}
		}
	}

	var compositeObjs object.Reader = rawComposite
	effectiveShallow := object.NormalizeIDSet(slices.Concat(repoShallow, newShallowBoundariesNeeded))
	if len(effectiveShallow) > 0 {
		compositeObjs = shallow.WithBoundaries(rawComposite, effectiveShallow)
	}

	// 7. Original NamePolicy check -> symbolic resolution -> resolved NamePolicy check
	// -> alias coalescing -> per-command target, unsent-target, shallow-permission, & closure checks!
	rec.Phase = "check-commands"
	resolvedCmds := make([]ResolvedPushCommand, len(rawCommands))
	namePol := opts.NamePolicy
	if fn, ok := namePol.(NamePolicyFunc); ok && fn == nil {
		namePol = nil
	}
	refLookupSrc := cmp.Or(opts.AllReferences, opts.References)
	kindRule := opts.TargetKindRule

	for i, cmd := range rawCommands {
		rc := ResolvedPushCommand{
			Index:            i,
			Original:         cmd,
			TakeoverSelected: len(opts.TakeoverSelectors) > 0 && MatchTakeoverSelectors(opts.TakeoverSelectors, cmd),
		}
		// Original name check BEFORE existence-dependent refusal.
		if namePol != nil {
			if nErr := namePol.CheckRefName(noFetchCtx, NameCheckRequest{
				Stage:   NameCheckOriginal,
				Command: cmd,
				Name:    cmd.Ref,
			}); nErr != nil {
				if noFetchCtx.Err() != nil && (errors.Is(nErr, context.Canceled) || errors.Is(nErr, context.DeadlineExceeded)) {
					return rec, noFetchCtx.Err()
				}
				var nre *NameRefusedError
				if !errors.As(nErr, &nre) {
					nre = &NameRefusedError{Command: cmd, Reason: nErr.Error(), Cause: nErr}
				}
				rc.Refused = true
				rc.ClientReason = redactPushClientReason(nre.Reason, nre)
				rc.RefusalCause = nre
				resolvedCmds[i] = rc
				continue
			}
		}

		// Symbolic resolution.
		res, resErr := reference.ResolveWithOptions(noFetchCtx, refLookupSrc, cmd.Ref, reference.ResolveOptions{MaxSymrefDepth: 64, Validator: reference.AllowAllValidator()})
		if resErr != nil {
			if errors.Is(resErr, reference.ErrNotExist) {
				rc.ResolvedName = cmd.Ref
				rc.HasResolved = true
				rc.Unborn = true
				rc.SymbolicChain = []reference.Name{cmd.Ref}
			} else if errors.Is(resErr, reference.ErrUnresolvable) {
				rc.Refused = true
				rc.ClientReason = "broken symref"
				rc.RefusalCause = resErr
				resolvedCmds[i] = rc
				continue
			} else {
				return rec, resErr
			}
		} else {
			rc.ResolvedName = res.Name
			rc.HasResolved = true
			rc.Unborn = res.Unborn
			rc.SymbolicChain = slices.Clone(res.Chain)
		}

		// Resolved destination NamePolicy check.
		if namePol != nil && rc.ResolvedName != cmd.Ref {
			if nErr := namePol.CheckRefName(noFetchCtx, NameCheckRequest{
				Stage:   NameCheckResolved,
				Command: cmd,
				Name:    rc.ResolvedName,
			}); nErr != nil {
				if noFetchCtx.Err() != nil && (errors.Is(nErr, context.Canceled) || errors.Is(nErr, context.DeadlineExceeded)) {
					return rec, noFetchCtx.Err()
				}
				var nre *NameRefusedError
				if !errors.As(nErr, &nre) {
					nre = &NameRefusedError{
						Command:     cmd,
						ResolvedRef: rc.ResolvedName,
						HasResolved: true,
						Reason:      nErr.Error(),
						Cause:       nErr,
					}
				}
				rc.Refused = true
				rc.ClientReason = redactPushClientReason(nre.Reason, nre)
				rc.RefusalCause = nre
				resolvedCmds[i] = rc
				continue
			}
		}
		resolvedCmds[i] = rc
	}

	// Alias coalescing & conflicting alias detection.
	var groups []CoalescedCommandGroup
	groupIdxByDest := make(map[string]int)
	cmdGroupIdx := make([]int, len(resolvedCmds))
	for i := range cmdGroupIdx {
		cmdGroupIdx[i] = -1
	}

	for i := range resolvedCmds {
		rc := &resolvedCmds[i]
		destKey := rc.Original.Ref.String()
		if rc.HasResolved {
			destKey = rc.ResolvedName.String()
		}
		gIdx, exists := groupIdxByDest[destKey]
		if !exists {
			gIdx = len(groups)
			groupIdxByDest[destKey] = gIdx
			groups = append(groups, CoalescedCommandGroup{
				GroupIndex:       gIdx,
				ResolvedName:     cmp.Or(rc.ResolvedName, rc.Original.Ref),
				Old:              rc.Original.Old,
				New:              rc.Original.New,
				MemberIndices:    []int{i},
				TakeoverSelected: rc.TakeoverSelected,
				Refused:          rc.Refused,
				ClientReason:     rc.ClientReason,
				RefusalCause:     rc.RefusalCause,
			})
			cmdGroupIdx[i] = gIdx
			continue
		}
		cmdGroupIdx[i] = gIdx
		g := &groups[gIdx]
		g.MemberIndices = append(g.MemberIndices, i)
		if rc.TakeoverSelected {
			g.TakeoverSelected = true
		}
		if g.Old != rc.Original.Old || g.New != rc.Original.New {
			conflictErr := &VerdictRejectedError{
				Scope:    "alias-conflict",
				Commands: []PushCommand{rc.Original},
				Reason:   "inconsistent alias commands targeting same reference",
			}
			g.Refused = true
			g.ClientReason = "inconsistent alias change"
			g.RefusalCause = conflictErr
		} else if rc.Refused && !g.Refused {
			g.Refused = true
			g.ClientReason = rc.ClientReason
			g.RefusalCause = rc.RefusalCause
		}
	}
	// Propagate group refusal (e.g. alias conflict or single-member refusal) to all
	// group members.
	propagateGroupRefusal := func(g *CoalescedCommandGroup) {
		for _, mIdx := range g.MemberIndices {
			resolvedCmds[mIdx].Refused = true
			if resolvedCmds[mIdx].ClientReason == "" {
				resolvedCmds[mIdx].ClientReason = g.ClientReason
				resolvedCmds[mIdx].RefusalCause = g.RefusalCause
			}
		}
	}
	for gi := range groups {
		if groups[gi].Refused {
			propagateGroupRefusal(&groups[gi])
		}
	}

	// Snapshot pre-push references once so target-closure checks can prune at
	// pre-push reference tips (never at objs.Has or bitmaps) and PushObjectSets
	// can reuse the identical pre-update snapshot.
	allRefsSnapshot, aErr := SnapshotServedView(noFetchCtx, format, refLookupSrc, nil, false, nil)
	if aErr != nil {
		return rec, aErr
	}
	var prePushTips prePushTipIndex
	if len(newShallowBoundariesNeeded) == 0 {
		prePushTips = resolvePrePushTipIndex(noFetchCtx, compositeObjs, allRefsSnapshot)
	}

	// Per-group target presence, type, unsent-target authority, shallow-update permission, and target-closure check!
	groupNewShallows := make([][]object.ID, len(groups))
	for gi := range groups {
		g := &groups[gi]
		if g.Refused || g.New.IsNull() {
			continue
		}
		if !arrivedIDSet[g.New] {
			// unsent New target must be admitted under view reachability (or store presence
			// at AnythingInStore)!
			var disp ProofDisposition
			if opts.IDPolicy == IDPolicyAnythingInStore {
				if _, oErr := objs.Object(noFetchCtx, g.New); oErr == nil {
					disp = memEval.record("unsent-target", g.New, ProofAdmittedStorePresent, false)
				} else if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
					disp = memEval.record("unsent-target", g.New, ProofAbsent, false)
				} else {
					syncMem()
					return rec, oErr
				}
			} else {
				var eErr error
				_, disp, eErr = memEval.evaluateUniform(noFetchCtx, "unsent-target", g.New, IDPolicyWithinView)
				if eErr != nil {
					syncMem()
					return rec, eErr
				}
			}
			syncMem()
			if disp == ProofInconclusive {
				return rec, &MembershipUnavailableError{
					Service:     ServiceReceivePack,
					Version:     ver,
					HasVersion:  true,
					Phase:       "check-commands",
					ID:          g.New,
					Ref:         g.ResolvedName,
					ProofPolicy: opts.ProofPolicy.String(),
					Bound:       opts.MembershipBounds.MaxVisitedObjects,
					Observed:    memEval.visitedUsed,
					Reason:      "unsent target membership proof inconclusive",
				}
			}
			if !disp.Admitted() {
				ovErr := &OutsideViewError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "check-commands",
					ID:         g.New,
					Ref:        g.ResolvedName,
					Policy:     opts.IDPolicy.String(),
					Reason:     "unsent target outside served view",
				}
				g.Refused = true
				g.ClientReason = "missing necessary objects"
				g.RefusalCause = ovErr
				propagateGroupRefusal(g)
				continue
			}
		}

		tObj, tErr := compositeObjs.Object(noFetchCtx, g.New)
		if tErr != nil {
			ovErr := &OutsideViewError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "check-commands",
				ID:         g.New,
				Ref:        g.ResolvedName,
				Policy:     opts.IDPolicy.String(),
				Reason:     "target object missing",
			}
			g.Refused = true
			g.ClientReason = "missing necessary objects"
			g.RefusalCause = ovErr
			propagateGroupRefusal(g)
			continue
		}

		if kindRule != nil {
			if reqKind, hasRule := kindRule(g.ResolvedName); hasRule && tObj.Kind() != reqKind {
				typeErr := &VerdictRejectedError{
					Scope:    "target-type",
					Commands: []PushCommand{{Old: g.Old, New: g.New, Ref: g.ResolvedName}},
					Reason:   fmt.Sprintf("trying to write non-%s object %s to %s", reqKind, g.New, g.ResolvedName),
				}
				g.Refused = true
				g.ClientReason = fmt.Sprintf("trying to write non-%s object", reqKind)
				g.RefusalCause = typeErr
				propagateGroupRefusal(g)
				continue
			}
		}

		reachedShallow, closureErr := verifyTargetClosure(noFetchCtx, compositeObjs, prePushTips, tObj, newShallowBoundariesNeeded)
		if closureErr != nil {
			g.Refused = true
			g.ClientReason = "missing necessary objects"
			g.RefusalCause = closureErr
			propagateGroupRefusal(g)
			continue
		}
		if len(reachedShallow) > 0 {
			if !opts.Features.AllowShallowUpdate || opts.Shallow == nil {
				shErr := &VerdictRejectedError{
					Scope:    "shallow-update",
					Commands: []PushCommand{{Old: g.Old, New: g.New, Ref: g.ResolvedName}},
					Reason:   "shallow file update not allowed",
				}
				g.Refused = true
				g.ClientReason = "shallow update not allowed"
				g.RefusalCause = shErr
				propagateGroupRefusal(g)
				continue
			}
			groupNewShallows[gi] = reachedShallow
		}
	}

	// 8. Verify push certificate & evaluate NoncePolicy.
	var certEv CertificateEvidence
	if pushReq.Certificate != nil {
		rec.Phase = "certificate"
		var cErr error
		certEv, cErr = VerifyPushCertificate(
			noFetchCtx,
			format,
			*pushReq.Certificate,
			opts.SignatureVerifier,
			challengeAdvertised,
			ex.Kind == ConversationStateless,
			PushCertNonceOptions{
				Secret:      opts.Nonce.Secret,
				Identity:    opts.Nonce.Identity,
				Clock:       opts.Nonce.Clock,
				SlopSeconds: opts.Nonce.SlopSeconds,
				IssuedNonce: issuedNonce,
				Codec:       opts.Nonce.Codec,
			},
		)
		if cErr != nil {
			return rec, cErr
		}
		rec.Certificate = certEv

		if opts.NoncePolicy != nil {
			if fn, ok := opts.NoncePolicy.(NoncePolicyFunc); !ok || fn != nil {
				if nErr := opts.NoncePolicy.AcceptNonce(certEv.Nonce); nErr != nil {
					var nbe *NonceBadError
					if !errors.As(nErr, &nbe) {
						nbe = &NonceBadError{
							Status:        certEv.Nonce.Status,
							IssuedNonce:   certEv.Nonce.IssuedNonce,
							ReceivedNonce: certEv.Nonce.ReceivedNonce,
							SlopSeconds:   certEv.Nonce.SignedAgeSeconds,
							PermittedSlop: certEv.Nonce.PermittedSlopSeconds,
							Reason:        nErr.Error(),
						}
					}
					return rejectWholePushBeforePublish(
						noFetchCtx, pw, format, ver, pushReq, rawCommands, resolvedCmds, cmdGroupIdx,
						nbe.Reason, nbe, CommandStateRejectedVerdict, opts.Limits.Wire, &rec,
					)
				}
			}
		}
	}

	// 9. Build PushObjectSets and invoke PushVerdict ONCE, followed by PreCommitPolicyHook,
	// then close the verdict-scoped quarantine composite reader!
	rec.Phase = "verdict"
	objSets := buildPushObjectSets(
		compositeObjs, view, allRefsSnapshot, groups, opts.CreationBaseline, opts.ReachabilityAccelerator,
		arrivedDistinctIDs, rec.ReceivedEntries, rec.ExternalBaseIDs, rec.PackBytesConsumed,
	)

	var allowCheckedOutRefs []reference.Name
	if opts.Verdict != nil {
		if fn, ok := opts.Verdict.(PushVerdictFunc); !ok || fn != nil {
			rec.VerdictInvoked = true
			vRes, vErr := opts.Verdict.EvaluatePush(noFetchCtx, PushVerdictRequest{
				Format:                format,
				Version:               ver,
				AuthenticatedUser:     ex.AuthenticatedUser,
				PeerAddress:           ex.PeerAddress,
				RepositoryPath:        ex.RepositoryPath,
				Atomic:                rec.EffectiveAtomic,
				PushOptionsNegotiated: rec.PushOptionsNegotiated,
				PushOptions:           slices.Clone(rec.PushOptions),
				Commands:              slices.Clone(resolvedCmds),
				Groups:                slices.Clone(groups),
				Certificate:           certEv,
				Objects:               compositeObjs,
				Sets:                  objSets,
				Events:                opts.Events,
				SendBand2:             sendBand2,
			})
			if vErr != nil {
				verdictReaderClosed.Store(true)
				if noFetchCtx.Err() != nil && (errors.Is(vErr, context.Canceled) || errors.Is(vErr, context.DeadlineExceeded)) {
					return rec, noFetchCtx.Err()
				}
				if errors.Is(vErr, ErrProgramRefused) || errors.Is(vErr, ErrServingFunctionFailed) {
					return rec, vErr
				}
				return rec, &ServingFunctionFailedError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "verdict",
					Role:       "PushVerdict",
					Reason:     vErr.Error(),
					Cause:      vErr,
				}
			}
			allowCheckedOutRefs = slices.Clone(vRes.AllowCheckedOutRefs)
			if vRes.RejectWhole {
				verdictReaderClosed.Store(true)
				wCause := vRes.WholeCause
				if wCause == nil {
					wCause = &VerdictRejectedError{
						Scope:    "whole-push",
						Commands: slices.Clone(rawCommands),
						Reason:   cmp.Or(vRes.WholeReason, "push rejected by policy"),
					}
				}
				return rejectWholePushBeforePublish(
					noFetchCtx, pw, format, ver, pushReq, rawCommands, resolvedCmds, cmdGroupIdx,
					cmp.Or(vRes.WholeReason, "pre-receive hook declined"), wCause, CommandStateRejectedVerdict, opts.Limits.Wire, &rec,
				)
			}
			for _, gr := range vRes.GroupRejections {
				if gr.GroupIndex < 0 || gr.GroupIndex >= len(groups) || groups[gr.GroupIndex].Refused {
					continue
				}
				gCause := gr.Cause
				if gCause == nil {
					gCause = &VerdictRejectedError{
						Scope:    "command",
						Commands: []PushCommand{{Old: groups[gr.GroupIndex].Old, New: groups[gr.GroupIndex].New, Ref: groups[gr.GroupIndex].ResolvedName}},
						Reason:   cmp.Or(gr.Reason, "hook declined"),
					}
				}
				groups[gr.GroupIndex].Refused = true
				groups[gr.GroupIndex].ClientReason = redactPushClientReason(gr.Reason, gCause)
				groups[gr.GroupIndex].RefusalCause = gCause
				for _, mIdx := range groups[gr.GroupIndex].MemberIndices {
					resolvedCmds[mIdx].Refused = true
					resolvedCmds[mIdx].ClientReason = groups[gr.GroupIndex].ClientReason
					resolvedCmds[mIdx].RefusalCause = gCause
				}
			}
		}
	}

	// Server-mandated PreCommitPolicyHook.
	if hasPreCommitHook {
		// Any built-in or verdict refusal rejects the entire push before publication!
		for _, g := range groups {
			if g.Refused {
				verdictReaderClosed.Store(true)
				return rejectAtomicPreExecution(
					noFetchCtx, pw, format, ver, pushReq, resolvedCmds, groups, cmdGroupIdx, opts.Limits.Wire, &rec,
				)
			}
		}
		pcRes, pcErr := opts.PreCommitHook.CheckPreCommit(noFetchCtx, PreCommitPolicyRequest{
			Format:                format,
			Version:               ver,
			AuthenticatedUser:     ex.AuthenticatedUser,
			PeerAddress:           ex.PeerAddress,
			RepositoryPath:        ex.RepositoryPath,
			PushOptionsNegotiated: rec.PushOptionsNegotiated,
			PushOptions:           slices.Clone(rec.PushOptions),
			Commands:              slices.Clone(resolvedCmds),
			Groups:                slices.Clone(groups),
			Certificate:           certEv,
			Objects:               compositeObjs,
		})
		if pcErr != nil {
			verdictReaderClosed.Store(true)
			if noFetchCtx.Err() != nil && (errors.Is(pcErr, context.Canceled) || errors.Is(pcErr, context.DeadlineExceeded)) {
				return rec, noFetchCtx.Err()
			}
			if errors.Is(pcErr, ErrServingFunctionFailed) {
				return rec, pcErr
			}
			return rec, &ServingFunctionFailedError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "precommit-hook",
				Role:       "PreCommitPolicyHook",
				Reason:     pcErr.Error(),
				Cause:      pcErr,
			}
		}
		if !pcRes.Accepted {
			verdictReaderClosed.Store(true)
			pcCause := &VerdictRejectedError{
				Scope:    "precommit-hook",
				Commands: slices.Clone(rawCommands),
				Reason:   cmp.Or(pcRes.Reason, "pre-commit policy refused push"),
			}
			return rejectWholePushBeforePublish(
				noFetchCtx, pw, format, ver, pushReq, rawCommands, resolvedCmds, cmdGroupIdx,
				cmp.Or(pcRes.Reason, "pre-commit policy refused push"), pcCause, CommandStateRejectedVerdict, opts.Limits.Wire, &rec,
			)
		}
	}

	// Close verdict-scoped quarantine composite reader immediately after verdict & pre-commit hook!
	verdictReaderClosed.Store(true)

	// If atomic is active and ANY group was refused prior to publication, reject
	// ALL commands before publishing quarantine objects!
	if rec.EffectiveAtomic {
		for _, g := range groups {
			if g.Refused {
				return rejectAtomicPreExecution(
					noFetchCtx, pw, format, ver, pushReq, resolvedCmds, groups, cmdGroupIdx, opts.Limits.Wire, &rec,
				)
			}
		}
	}

	// Count accepted updates, including eligible takeover-selected groups.
	acceptedGroupCount := 0
	for _, g := range groups {
		if !g.Refused {
			acceptedGroupCount++
		}
	}
	if acceptedGroupCount == 0 {
		return finishReceivePackOutcomes(
			noFetchCtx, pw, format, ver, pushReq, objs, resolvedCmds, groups, cmdGroupIdx,
			nil, nil, certEv, sendBand2, opts, &rec,
		)
	}

	// 10. Publish quarantine objects (and update shallow boundary if needed) BEFORE
	// takeover or reference updates.
	var acceptedNewShallows []object.ID
	for gi, g := range groups {
		if !g.Refused && len(groupNewShallows[gi]) > 0 {
			acceptedNewShallows = append(acceptedNewShallows, groupNewShallows[gi]...)
		}
	}
	acceptedNewShallows = object.NormalizeIDSet(acceptedNewShallows)

	rec.Phase = "publish"
	pubFn := func(pubCtx context.Context, dst object.Persister) error {
		if len(rec.ReceivedEntries) == 0 {
			return nil
		}
		if len(rec.ReceivedEntries) >= opts.UnpackLimit {
			if completedFixedThinDest != nil && completedFixedThinSize > 0 {
				if streamPub := resolvePackStreamPublisher(opts.Publisher, dst); streamPub != nil {
					secR := io.NewSectionReader(completedFixedThinDest, 0, completedFixedThinSize)
					pName, pubErr := streamPub.PublishPackStream(pubCtx, secR, completedIdxEntries, completedPackChecksum, pack.DefaultPublishOptions())
					if pubErr == nil {
						rec.PublishedViaPack = true
						rec.PublishedPackName = pName
						return nil
					}
					if !errors.Is(pubErr, object.ErrCapabilityUnavailable) {
						return pubErr
					}
				} else if packPub := resolvePackPublisher(opts.Publisher, dst); packPub != nil {
					secR := io.NewSectionReader(completedFixedThinDest, 0, completedFixedThinSize)
					rawPack, rErr := io.ReadAll(secR)
					if rErr != nil {
						return rErr
					}
					pName, pubErr := packPub.PublishPack(pubCtx, rawPack, completedIdxEntries, completedPackChecksum, pack.DefaultPublishOptions())
					if pubErr == nil {
						rec.PublishedViaPack = true
						rec.PublishedPackName = pName
						return nil
					}
					if !errors.Is(pubErr, object.ErrCapabilityUnavailable) {
						return pubErr
					}
				}
			} else if packPub := resolvePackPublisher(opts.Publisher, dst); packPub != nil && len(completedPackBytes) > 0 {
				pName, pubErr := packPub.PublishPack(pubCtx, completedPackBytes, completedIdxEntries, completedPackChecksum, pack.DefaultPublishOptions())
				if pubErr == nil {
					rec.PublishedViaPack = true
					rec.PublishedPackName = pName
					return nil
				}
				if !errors.Is(pubErr, object.ErrCapabilityUnavailable) {
					return pubErr
				}
			}
		}
		// Fall back to Persister.Persist over distinct arrived objects!
		openStage := stageReader
		if openStage == nil {
			return nil
		}
		if dst == nil {
			return &object.CapabilityUnavailableError{Capability: "object.Persister"}
		}
		toPersist := make([]object.Object, 0, len(arrivedDistinctIDs))
		for _, id := range arrivedDistinctIDs {
			sobj, oErr := openStage.Object(pubCtx, id)
			if oErr != nil {
				return oErr
			}
			toPersist = append(toPersist, sobj)
		}
		return dst.Persist(pubCtx, toPersist...)
	}

	if len(acceptedNewShallows) > 0 && opts.Shallow != nil {
		acceptedReplacement := object.NormalizeIDSet(slices.Concat(repoShallow, acceptedNewShallows))
		shRes, shErr := opts.Shallow.ChangeShallow(noFetchCtx, shallow.ChangeOptions{
			Expected:    repoShallow,
			Replacement: acceptedReplacement,
			Persist: func(pCtx context.Context, scopedDst object.Persister) error {
				return pubFn(pCtx, cmp.Or(scopedDst, opts.Persister))
			},
		})
		if shErr != nil {
			sendUnpackFailReport("unpacker error", "unpacker error")
			return rec, shErr
		}
		rec.ObjectsPublished = len(rec.ReceivedEntries) > 0
		rec.ShallowUpdated = true
		rec.PreviousShallow = slices.Clone(shRes.Previous)
		rec.CurrentShallow = slices.Clone(shRes.Boundary)
		objs = shallow.WithBoundaries(baseUnlockedObjs, shRes.Boundary)
	} else {
		if pubErr := pubFn(noFetchCtx, opts.Persister); pubErr != nil {
			sendUnpackFailReport("unpacker error", "unpacker error")
			return rec, pubErr
		}
		rec.ObjectsPublished = len(rec.ReceivedEntries) > 0
	}

	// Quarantine objects are now durable in repository storage; release staging!
	cleanupQuarantine()

	// 11. Execute PushTakeover for selected eligible groups, then apply ordinary &
	// fall-through reference updates, notifications, and status report!
	return executePostPublishUpdatesAndReport(
		noFetchCtx, pw, format, ver, pushReq, objs, resolvedCmds, groups, cmdGroupIdx,
		certEv, allowCheckedOutRefs, sendBand2, opts, &rec,
	)
}

func verifyReceivedObjectLinks(
	noFetchCtx context.Context,
	id object.ID,
	kind object.Kind,
	rawComposite object.Reader,
	baseObjs object.Reader,
	arrivedIDSet map[object.ID]bool,
	admittedPushShallow map[object.ID]bool,
	idPolicy IDPolicy,
	memEval *membershipEvaluator,
	ver ProtocolVersion,
) ([]object.ID, error) {
	obj, err := rawComposite.Object(noFetchCtx, id)
	if err != nil {
		return nil, err
	}
	if obj.Kind() != kind {
		return nil, &object.UnexpectedObjectTypeError{
			ID:       id,
			Expected: kind,
			Actual:   obj.Kind(),
		}
	}

	verifyChildLink := func(linkID object.ID, expectedKind object.Kind) error {
		if arrivedIDSet[linkID] {
			lObj, lErr := rawComposite.Object(noFetchCtx, linkID)
			if lErr != nil {
				return &OutsideViewError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "links",
					ID:         linkID,
					Policy:     idPolicy.String(),
					Reason:     fmt.Sprintf("received object %s links missing object %s", id, linkID),
				}
			}
			if lObj.Kind() != expectedKind {
				return &object.UnexpectedObjectTypeError{
					ID:       linkID,
					Expected: expectedKind,
					Actual:   lObj.Kind(),
				}
			}
			return nil
		}

		if idPolicy == IDPolicyAnythingInStore {
			lObj, oErr := baseObjs.Object(noFetchCtx, linkID)
			if oErr == nil {
				memEval.record("link", linkID, ProofAdmittedStorePresent, false)
				if lObj.Kind() != expectedKind {
					return &object.UnexpectedObjectTypeError{
						ID:       linkID,
						Expected: expectedKind,
						Actual:   lObj.Kind(),
					}
				}
				return nil
			}
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				memEval.record("link", linkID, ProofAbsent, false)
				return &OutsideViewError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "links",
					ID:         linkID,
					Policy:     idPolicy.String(),
					Reason:     fmt.Sprintf("received object %s links missing object %s", id, linkID),
				}
			}
			return oErr
		}

		lObj, disp, eErr := memEval.evaluateUniform(noFetchCtx, "link", linkID, IDPolicyWithinView)
		if eErr != nil {
			return eErr
		}
		if disp == ProofInconclusive {
			return &MembershipUnavailableError{
				Service:     ServiceReceivePack,
				Version:     ver,
				HasVersion:  true,
				Phase:       "links",
				ID:          linkID,
				ProofPolicy: memEval.proofPolicy.String(),
				Bound:       memEval.bounds.MaxVisitedObjects,
				Observed:    memEval.visitedUsed,
				Reason:      "linked object membership proof inconclusive",
			}
		}
		if !disp.Admitted() {
			return &OutsideViewError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "links",
				ID:         linkID,
				Policy:     idPolicy.String(),
				Reason:     fmt.Sprintf("received object %s links object %s outside link authority", id, linkID),
			}
		}
		if lObj.Kind() != expectedKind {
			return &object.UnexpectedObjectTypeError{
				ID:       linkID,
				Expected: expectedKind,
				Actual:   lObj.Kind(),
			}
		}
		return nil
	}

	switch kind {
	case object.KindBlob:
		if _, rErr := object.ReadAll(noFetchCtx, obj); rErr != nil {
			return nil, rErr
		}
		return nil, nil

	case object.KindTree:
		tr, ok := obj.(object.Tree)
		if !ok {
			wrapped, wErr := object.NewLazyObject(id, object.KindTree, obj, rawComposite)
			if wErr != nil {
				return nil, wErr
			}
			tr = wrapped.(object.Tree)
		}
		entries, eErr := tr.Entries(noFetchCtx)
		if eErr != nil {
			return nil, eErr
		}
		for _, te := range entries {
			if te.Mode() == object.ModeGitlink {
				continue
			}
			expKind := object.KindBlob
			if te.Mode() == object.ModeDir {
				expKind = object.KindTree
			}
			if lErr := verifyChildLink(te.TargetID(), expKind); lErr != nil {
				return nil, lErr
			}
		}
		return nil, nil

	case object.KindCommit:
		cm, ok := obj.(object.Commit)
		if !ok {
			wrapped, wErr := object.NewLazyObject(id, object.KindCommit, obj, rawComposite)
			if wErr != nil {
				return nil, wErr
			}
			cm = wrapped.(object.Commit)
		}
		if _, aErr := cm.Author(noFetchCtx); aErr != nil {
			return nil, aErr
		}
		if _, cErr := cm.Committer(noFetchCtx); cErr != nil {
			return nil, cErr
		}
		trLink, tErr := cm.Tree(noFetchCtx)
		if tErr != nil {
			return nil, tErr
		}
		if lErr := verifyChildLink(trLink.ID(), object.KindTree); lErr != nil {
			return nil, lErr
		}
		parents, pErr := cm.Parents(noFetchCtx)
		if pErr != nil {
			return nil, pErr
		}
		var missingParents []object.ID
		for _, pLink := range parents {
			pid := pLink.ID()
			if arrivedIDSet[pid] {
				if lErr := verifyChildLink(pid, object.KindCommit); lErr != nil {
					return nil, lErr
				}
				continue
			}
			_, bErr := baseObjs.Object(noFetchCtx, pid)
			if bErr != nil {
				if errors.Is(bErr, object.ErrNotFound) || errors.Is(bErr, promisor.ErrPromised) {
					if admittedPushShallow[id] {
						missingParents = append(missingParents, pid)
						continue
					}
					memEval.record("link", pid, ProofAbsent, false)
					return nil, &OutsideViewError{
						Service:    ServiceReceivePack,
						Version:    ver,
						HasVersion: true,
						Phase:      "links",
						ID:         pid,
						Policy:     idPolicy.String(),
						Reason:     fmt.Sprintf("received commit %s links missing parent %s", id, pid),
					}
				}
				return nil, bErr
			}
			// Parent IS held in baseObjs: shallow exemption never excuses a held parent
			// outside link authority!
			if lErr := verifyChildLink(pid, object.KindCommit); lErr != nil {
				return nil, lErr
			}
		}
		return missingParents, nil

	case object.KindTag:
		tg, ok := obj.(object.Tag)
		if !ok {
			wrapped, wErr := object.NewLazyObject(id, object.KindTag, obj, rawComposite)
			if wErr != nil {
				return nil, wErr
			}
			tg = wrapped.(object.Tag)
		}
		if _, nErr := tg.Name(noFetchCtx); nErr != nil {
			return nil, nErr
		}
		if _, _, tgrErr := tg.Tagger(noFetchCtx); tgrErr != nil {
			return nil, tgrErr
		}
		tgtLink, tgtErr := tg.Target(noFetchCtx)
		if tgtErr != nil {
			return nil, tgtErr
		}
		if lErr := verifyChildLink(tgtLink.ID(), tgtLink.Kind()); lErr != nil {
			return nil, lErr
		}
		return nil, nil

	default:
		return nil, &object.InvalidKindError{ID: id, Kind: kind}
	}
}

type prePushTipIndex struct {
	commits map[object.ID]object.Commit
	roots   map[object.ID]bool
}

func resolvePrePushTipIndex(
	noFetchCtx context.Context,
	compositeObjs object.Reader,
	allRefsSnapshot *ServedView,
) prePushTipIndex {
	if allRefsSnapshot == nil || len(allRefsSnapshot.entries) == 0 {
		return prePushTipIndex{}
	}
	commits := make(map[object.ID]object.Commit, len(allRefsSnapshot.entries))
	roots := make(map[object.ID]bool)
	seen := make(map[object.ID]bool, len(allRefsSnapshot.entries))
	for _, sr := range allRefsSnapshot.entries {
		if sr.Unborn || !sr.ID.IsSet() || sr.ID.IsNull() || seen[sr.ID] {
			continue
		}
		seen[sr.ID] = true
		cur, err := compositeObjs.Object(noFetchCtx, sr.ID)
		if err != nil {
			continue
		}
		visitedTags := map[object.ID]bool{cur.ID(): true}
		valid := true
		for cur.Kind() == object.KindTag {
			tg, ok := cur.(object.Tag)
			if !ok {
				wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindTag, cur, compositeObjs)
				if wErr != nil {
					valid = false
					break
				}
				tg = wrapped.(object.Tag)
			}
			tgt, tErr := tg.Target(noFetchCtx)
			if tErr != nil || visitedTags[tgt.ID()] {
				valid = false
				break
			}
			visitedTags[tgt.ID()] = true
			nxt, nErr := compositeObjs.Object(noFetchCtx, tgt.ID())
			if nErr != nil || nxt.Kind() != tgt.Kind() {
				valid = false
				break
			}
			cur = nxt
		}
		if !valid {
			continue
		}
		seen[cur.ID()] = true
		if cur.Kind() == object.KindCommit {
			if cm, ok := cur.(object.Commit); ok {
				commits[cur.ID()] = object.BindReader(cm, compositeObjs).(object.Commit)
			} else if wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindCommit, cur, compositeObjs); wErr == nil {
				commits[cur.ID()] = wrapped.(object.Commit)
			}
		} else {
			roots[cur.ID()] = true
		}
	}
	return prePushTipIndex{commits: commits, roots: roots}
}

func verifyTargetClosure(
	noFetchCtx context.Context,
	compositeObjs object.Reader,
	prePushTips prePushTipIndex,
	targetObj object.Object,
	newShallowBoundaries []object.ID,
) ([]object.ID, error) {
	newShallowSet := make(map[object.ID]bool, len(newShallowBoundaries))
	for _, id := range newShallowBoundaries {
		newShallowSet[id] = true
	}

	var starts []object.Commit
	var tagRoots []revision.ExplicitRoot
	cur := targetObj
	visitedTags := map[object.ID]bool{cur.ID(): true}
	for cur.Kind() == object.KindTag {
		tagRoots = append(tagRoots, revision.ExplicitObjectRoot(cur))
		tg, ok := cur.(object.Tag)
		if !ok {
			wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindTag, cur, compositeObjs)
			if wErr != nil {
				return nil, wErr
			}
			tg = wrapped.(object.Tag)
		}
		if _, nErr := tg.Name(noFetchCtx); nErr != nil {
			return nil, nErr
		}
		if _, _, tgrErr := tg.Tagger(noFetchCtx); tgrErr != nil {
			return nil, tgrErr
		}
		tgtLink, tErr := tg.Target(noFetchCtx)
		if tErr != nil {
			return nil, tErr
		}
		if visitedTags[tgtLink.ID()] {
			return nil, &object.CorruptError{ID: targetObj.ID(), Detail: "tag cycle in target closure"}
		}
		visitedTags[tgtLink.ID()] = true
		nxt, nErr := compositeObjs.Object(noFetchCtx, tgtLink.ID())
		if nErr != nil {
			return nil, nErr
		}
		if nxt.Kind() != tgtLink.Kind() {
			return nil, &object.UnexpectedObjectTypeError{
				ID:       tgtLink.ID(),
				Expected: tgtLink.Kind(),
				Actual:   nxt.Kind(),
			}
		}
		cur = nxt
	}

	runWalk := func(walkStarts []object.Commit, walkRoots []revision.ExplicitRoot) ([]object.ID, revision.ObjectWalkReport, error) {
		var reached []object.ID
		seenReached := make(map[object.ID]bool)
		def := revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts:  walkStarts,
				Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
			},
			Roots: walkRoots,
			Options: revision.ObjectWalkOptions{
				Exclusion:     revision.ExclusionPlain,
				MissingPolicy: revision.MissingFail,
				PathMode:      revision.ObjectPathsNone,
			},
		}
		rep, wErr := revision.WalkObjects(noFetchCtx, compositeObjs, def, func(ent revision.ObjectWalkEntry) error {
			if ent.Kind == object.KindCommit && newShallowSet[ent.ID] && !seenReached[ent.ID] {
				seenReached[ent.ID] = true
				reached = append(reached, ent.ID)
			}
			return nil
		})
		return reached, rep, wErr
	}

	checkWalkReport := func(reached []object.ID, rep revision.ObjectWalkReport, wErr error) ([]object.ID, error) {
		if wErr != nil {
			return reached, wErr
		}
		if len(rep.PromisedCuts) > 0 {
			return reached, &promisor.PromisedError{ID: rep.PromisedCuts[0].ID}
		}
		if len(rep.PromisedLeaves) > 0 {
			return reached, &promisor.PromisedError{ID: rep.PromisedLeaves[0].ID}
		}
		return reached, nil
	}

	hasPrePushTips := len(newShallowBoundaries) == 0 && (len(prePushTips.commits) > 0 || len(prePushTips.roots) > 0)
	if !hasPrePushTips {
		roots := tagRoots
		if cur.Kind() == object.KindCommit {
			cm, ok := cur.(object.Commit)
			if !ok {
				wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindCommit, cur, compositeObjs)
				if wErr != nil {
					return nil, wErr
				}
				cm = wrapped.(object.Commit)
			} else {
				cm = object.BindReader(cm, compositeObjs).(object.Commit)
			}
			starts = append(starts, cm)
		} else {
			roots = append(slices.Clone(tagRoots), revision.ExplicitObjectRoot(cur))
		}
		reached, rep, wErr := runWalk(starts, roots)
		return checkWalkReport(reached, rep, wErr)
	}

	hasPromisor, hpErr := promisor.HasActivePromisor(noFetchCtx, compositeObjs)
	if hpErr != nil {
		return nil, hpErr
	}
	if cur.Kind() != object.KindCommit {
		if !hasPromisor && prePushTips.roots[cur.ID()] {
			return nil, nil
		}
		roots := append(slices.Clone(tagRoots), revision.ExplicitObjectRoot(cur))
		reached, rep, wErr := runWalk(nil, roots)
		return checkWalkReport(reached, rep, wErr)
	}

	var startCommit object.Commit
	if cm, ok := cur.(object.Commit); ok {
		startCommit = object.BindReader(cm, compositeObjs).(object.Commit)
	} else {
		wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindCommit, cur, compositeObjs)
		if wErr != nil {
			return nil, wErr
		}
		startCommit = wrapped.(object.Commit)
	}

	// Prune commit descent strictly at pre-push AllReferences commit tips (never
	// objs.Has or bitmaps) while checking cycles and parent links in O(pushed).
	type commitFrame struct {
		cm      object.Commit
		parents []object.Commit
		idx     int
		loaded  bool
	}
	state := make(map[object.ID]uint8)
	var positiveTrees []revision.ExplicitRoot
	seenPosTree := make(map[object.ID]bool)
	excludedTreeIDs := make(map[object.ID]bool)
	var excludedTreeOrder []object.ID

	recordBoundaryTip := func(preCommit object.Commit) {
		if hasPromisor {
			return
		}
		if exTr, tErr := preCommit.Tree(noFetchCtx); tErr == nil && !excludedTreeIDs[exTr.ID()] {
			excludedTreeIDs[exTr.ID()] = true
			excludedTreeOrder = append(excludedTreeOrder, exTr.ID())
		}
	}

	stack := []commitFrame{{cm: startCommit}}
	for len(stack) > 0 {
		if err := noFetchCtx.Err(); err != nil {
			return nil, err
		}
		top := &stack[len(stack)-1]
		cid := top.cm.ID()
		if !top.loaded {
			if preCommit, isTip := prePushTips.commits[cid]; isTip {
				state[cid] = 2
				stack = stack[:len(stack)-1]
				recordBoundaryTip(preCommit)
				continue
			}
			state[cid] = 1
			tr, tErr := top.cm.Tree(noFetchCtx)
			if tErr != nil {
				return nil, tErr
			}
			tID := tr.ID()
			if !seenPosTree[tID] {
				seenPosTree[tID] = true
				positiveTrees = append(positiveTrees, revision.ExplicitTreePathRoot(tID, ""))
			}
			parents, pErr := top.cm.Parents(noFetchCtx)
			if pErr != nil {
				return nil, pErr
			}
			top.parents = parents
			top.loaded = true
		}
		if top.idx >= len(top.parents) {
			state[cid] = 2
			stack = stack[:len(stack)-1]
			continue
		}
		p := top.parents[top.idx]
		top.idx++
		pid := p.ID()
		switch state[pid] {
		case 1:
			return nil, &revision.GraphCycleError{Cycle: []object.ID{pid}}
		case 2:
			continue
		default:
			if preCommit, isTip := prePushTips.commits[pid]; isTip {
				state[pid] = 2
				recordBoundaryTip(preCommit)
				continue
			}
			pObj, lErr := compositeObjs.Object(noFetchCtx, pid)
			if lErr != nil {
				return nil, lErr
			}
			if pObj.Kind() != object.KindCommit {
				return nil, &object.UnexpectedObjectTypeError{
					ID:       pid,
					Expected: object.KindCommit,
					Actual:   pObj.Kind(),
				}
			}
			var pcm object.Commit
			if c, ok := pObj.(object.Commit); ok {
				pcm = object.BindReader(c, compositeObjs).(object.Commit)
			} else {
				wrapped, wErr := object.NewLazyObject(pid, object.KindCommit, pObj, compositeObjs)
				if wErr != nil {
					return nil, wErr
				}
				pcm = wrapped.(object.Commit)
			}
			stack = append(stack, commitFrame{cm: pcm})
		}
	}

	if len(positiveTrees) == 0 {
		if hasPromisor {
			tr, tErr := startCommit.Tree(noFetchCtx)
			if tErr != nil {
				return nil, tErr
			}
			reached, rep, wErr := runWalk(nil, []revision.ExplicitRoot{revision.ExplicitTreePathRoot(tr.ID(), "")})
			return checkWalkReport(reached, rep, wErr)
		}
		return nil, nil
	}

	if len(excludedTreeOrder) > 0 {
		walkRoots := make([]revision.ExplicitRoot, 0, len(positiveTrees)+len(excludedTreeOrder))
		walkRoots = append(walkRoots, positiveTrees...)
		for _, exTID := range excludedTreeOrder {
			if !seenPosTree[exTID] {
				walkRoots = append(walkRoots, revision.ExplicitTreePathRoot(exTID, "").WithExcluded(true))
			}
		}
		reached, rep, wErr := runWalk(nil, walkRoots)
		if (errors.Is(wErr, object.ErrNotFound) || errors.Is(wErr, promisor.ErrPromised) || len(rep.PromisedCuts) > 0 || len(rep.PromisedLeaves) > 0) && noFetchCtx.Err() == nil {
			// Re-verify positive pushed trees alone if a pre-push boundary tree hit a broken/promised subtree.
			reached, rep, wErr = runWalk(nil, positiveTrees)
		}
		return checkWalkReport(reached, rep, wErr)
	}

	reached, rep, wErr := runWalk(nil, positiveTrees)
	return checkWalkReport(reached, rep, wErr)
}

func collectExactObjectClosure(
	noFetchCtx context.Context,
	objs object.Reader,
	rootIDs []object.ID,
	strict bool,
	objAccel revision.ObjectReachabilityAccelerator,
) ([]object.ID, map[object.ID]bool, error) {
	if len(rootIDs) == 0 {
		return nil, nil, nil
	}
	var starts []object.Commit
	var roots []revision.ExplicitRoot
	seenStart := make(map[object.ID]bool, len(rootIDs))
	for _, rid := range rootIDs {
		if !rid.IsSet() || rid.IsNull() || seenStart[rid] {
			continue
		}
		seenStart[rid] = true
		obj, err := objs.Object(noFetchCtx, rid)
		if err != nil {
			if !strict && (errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised)) {
				continue
			}
			return nil, nil, err
		}
		if obj.Kind() == object.KindCommit {
			if cm, ok := obj.(object.Commit); ok {
				starts = append(starts, cm)
			} else if wrapped, wErr := object.NewLazyObject(rid, object.KindCommit, obj, objs); wErr == nil {
				starts = append(starts, wrapped.(object.Commit))
			}
		} else {
			roots = append(roots, revision.ExplicitObjectRoot(obj))
		}
	}
	if len(starts) == 0 && len(roots) == 0 {
		return nil, nil, nil
	}
	missPol := revision.MissingOmit
	if strict {
		missPol = revision.MissingFail
	}
	var order []object.ID
	set := make(map[object.ID]bool)
	rep, err := revision.WalkObjects(noFetchCtx, objs, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts: starts,
		},
		Roots: roots,
		Options: revision.ObjectWalkOptions{
			MissingPolicy: missPol,
			PathMode:      revision.ObjectPathsNone,
			Accelerator:   objAccel,
		},
	}, func(ent revision.ObjectWalkEntry) error {
		if !set[ent.ID] {
			set[ent.ID] = true
			order = append(order, ent.ID)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if strict {
		if len(rep.PromisedCuts) > 0 {
			return nil, nil, &promisor.PromisedError{ID: rep.PromisedCuts[0].ID}
		}
		if len(rep.PromisedLeaves) > 0 {
			return nil, nil, &promisor.PromisedError{ID: rep.PromisedLeaves[0].ID}
		}
	}
	return order, set, nil
}

func collectExactObjectDifference(
	noFetchCtx context.Context,
	objs object.Reader,
	posRootIDs []object.ID,
	exclRootIDs []object.ID,
	objAccel revision.ObjectReachabilityAccelerator,
) ([]object.ID, error) {
	if len(posRootIDs) == 0 {
		return nil, nil
	}
	if len(exclRootIDs) == 0 {
		order, _, err := collectExactObjectClosure(noFetchCtx, objs, posRootIDs, true, objAccel)
		return order, err
	}

	var starts []object.Commit
	var excludes []object.Commit
	var roots []revision.ExplicitRoot

	seenPos := make(map[object.ID]bool, len(posRootIDs))
	for _, rid := range posRootIDs {
		if !rid.IsSet() || rid.IsNull() || seenPos[rid] {
			continue
		}
		seenPos[rid] = true
		obj, err := objs.Object(noFetchCtx, rid)
		if err != nil {
			return nil, err
		}
		if obj.Kind() == object.KindCommit {
			if cm, ok := obj.(object.Commit); ok {
				starts = append(starts, cm)
			} else if wrapped, wErr := object.NewLazyObject(rid, object.KindCommit, obj, objs); wErr == nil {
				starts = append(starts, wrapped.(object.Commit))
			}
		} else {
			roots = append(roots, revision.ExplicitObjectRoot(obj))
		}
	}
	if len(starts) == 0 && len(roots) == 0 {
		return nil, nil
	}
	posRoots := slices.Clone(roots)

	seenExcl := make(map[object.ID]bool, len(exclRootIDs))
	for _, rid := range exclRootIDs {
		if !rid.IsSet() || rid.IsNull() || seenExcl[rid] {
			continue
		}
		seenExcl[rid] = true
		obj, err := objs.Object(noFetchCtx, rid)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				continue
			}
			return nil, err
		}
		if obj.Kind() == object.KindCommit {
			if cm, ok := obj.(object.Commit); ok {
				excludes = append(excludes, cm)
			} else if wrapped, wErr := object.NewLazyObject(rid, object.KindCommit, obj, objs); wErr == nil {
				excludes = append(excludes, wrapped.(object.Commit))
			}
		} else {
			roots = append(roots, revision.ExplicitIDRoot(rid).WithExcluded(true))
		}
	}

	if len(excludes) == 0 && len(roots) == 0 {
		return nil, nil
	}

	var order []object.ID
	set := make(map[object.ID]bool)
	rep, err := revision.WalkObjects(noFetchCtx, objs, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   starts,
			Excludes: excludes,
		},
		Roots: roots,
		Options: revision.ObjectWalkOptions{
			Exclusion:     revision.ExclusionExact,
			MissingPolicy: revision.MissingFail,
			PathMode:      revision.ObjectPathsNone,
			Accelerator:   objAccel,
		},
	}, func(ent revision.ObjectWalkEntry) error {
		if !set[ent.ID] {
			set[ent.ID] = true
			order = append(order, ent.ID)
		}
		return nil
	})
	if err == nil && len(rep.PromisedCuts) == 0 && len(rep.PromisedLeaves) == 0 {
		return order, nil
	}
	if noFetchCtx.Err() != nil {
		return nil, err
	}
	// Fallback when an excluded root hits a missing or promised object so excluded cuts stay omitted while non-excluded positive cuts still fail strictly.
	_, exSet, eErr := collectExactObjectClosure(noFetchCtx, objs, exclRootIDs, false, objAccel)
	if eErr != nil {
		return nil, eErr
	}
	var out []object.ID
	seenOut := make(map[object.ID]bool)
	emitID := func(id object.ID) {
		if !exSet[id] && !seenOut[id] {
			seenOut[id] = true
			out = append(out, id)
		}
	}
	queue := make([]object.Commit, 0, len(starts))
	seenCommit := make(map[object.ID]bool, len(starts))
	for _, sc := range starts {
		if exSet[sc.ID()] || seenCommit[sc.ID()] {
			continue
		}
		seenCommit[sc.ID()] = true
		queue = append(queue, sc)
	}
	for len(queue) > 0 {
		if err := noFetchCtx.Err(); err != nil {
			return nil, err
		}
		cm := queue[0]
		queue = queue[1:]
		emitID(cm.ID())
		tr, tErr := cm.Tree(noFetchCtx)
		if tErr != nil {
			return nil, tErr
		}
		if !exSet[tr.ID()] {
			posRoots = append(posRoots, revision.ExplicitObjectRoot(tr))
		}
		parents, pErr := cm.Parents(noFetchCtx)
		if pErr != nil {
			return nil, pErr
		}
		for _, p := range parents {
			pid := p.ID()
			if exSet[pid] || seenCommit[pid] {
				continue
			}
			// Verify non-excluded parent commit exists in objs before traversing.
			pObj, oErr := objs.Object(noFetchCtx, pid)
			if oErr != nil {
				return nil, oErr
			}
			pcm, ok := pObj.(object.Commit)
			if !ok {
				wrapped, wErr := object.NewLazyObject(pid, object.KindCommit, pObj, objs)
				if wErr != nil {
					return nil, wErr
				}
				pcm = wrapped.(object.Commit)
			}
			seenCommit[pid] = true
			queue = append(queue, pcm)
		}
	}
	if len(posRoots) > 0 {
		fbRep, fbErr := revision.WalkObjects(noFetchCtx, objs, revision.ObjectWalkDefinition{
			Roots: posRoots,
			Options: revision.ObjectWalkOptions{
				MissingPolicy: revision.MissingFail,
				PathMode:      revision.ObjectPathsNone,
				Accelerator:   objAccel,
			},
		}, func(ent revision.ObjectWalkEntry) error {
			emitID(ent.ID)
			return nil
		})
		if fbErr != nil {
			return nil, fbErr
		}
		if len(fbRep.PromisedCuts) > 0 {
			return nil, &promisor.PromisedError{ID: fbRep.PromisedCuts[0].ID}
		}
		if len(fbRep.PromisedLeaves) > 0 {
			return nil, &promisor.PromisedError{ID: fbRep.PromisedLeaves[0].ID}
		}
	}
	return out, nil
}

func isCommitReachableFromViewTips(noFetchCtx context.Context, objs object.Reader, viewTipIDs []object.ID, targetID object.ID) (bool, bool, error) {
	tObj, err := objs.Object(noFetchCtx, targetID)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return false, false, nil
		}
		return false, false, err
	}
	if tObj.Kind() != object.KindCommit {
		return false, false, nil
	}
	var tipCommits []object.Commit
	for _, vid := range viewTipIDs {
		vObj, vErr := objs.Object(noFetchCtx, vid)
		if vErr != nil {
			continue
		}
		visited := map[object.ID]bool{vObj.ID(): true}
		for vObj.Kind() == object.KindTag {
			tg, ok := vObj.(object.Tag)
			if !ok {
				wrapped, wErr := object.NewLazyObject(vObj.ID(), object.KindTag, vObj, objs)
				if wErr != nil {
					break
				}
				tg = wrapped.(object.Tag)
			}
			tgt, tgErr := tg.Target(noFetchCtx)
			if tgErr != nil || visited[tgt.ID()] {
				break
			}
			visited[tgt.ID()] = true
			nxt, nErr := objs.Object(noFetchCtx, tgt.ID())
			if nErr != nil {
				break
			}
			vObj = nxt
		}
		if vObj.Kind() == object.KindCommit {
			if cm, ok := vObj.(object.Commit); ok {
				tipCommits = append(tipCommits, cm)
			} else if wrapped, wErr := object.NewLazyObject(vObj.ID(), object.KindCommit, vObj, objs); wErr == nil {
				tipCommits = append(tipCommits, wrapped.(object.Commit))
			}
		}
	}
	if len(tipCommits) == 0 {
		return true, false, nil
	}
	var found bool
	stopWalk := errors.New("found")
	_, wErr := revision.Walk(noFetchCtx, revision.WalkDefinition{
		Starts:  tipCommits,
		Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
	}, func(ent revision.WalkEntry) error {
		if ent.Commit.ID() == targetID {
			found = true
			return stopWalk
		}
		return nil
	})
	if wErr != nil && !errors.Is(wErr, stopWalk) {
		if errors.Is(wErr, object.ErrNotFound) || errors.Is(wErr, promisor.ErrPromised) {
			return false, false, nil
		}
		return false, false, wErr
	}
	return true, found, nil
}

func buildPushObjectSets(
	compositeObjs object.Reader,
	view *ServedView,
	allRefsSnapshot *ServedView,
	groups []CoalescedCommandGroup,
	creationBaseline CreationBaselineResolver,
	objAccel revision.ObjectReachabilityAccelerator,
	arrivedDistinctIDs []object.ID,
	arrivedEntries []ArrivedEntrySummary,
	externalBaseIDs []object.ID,
	consumedBytes uint64,
) PushObjectSets {
	var viewTipIDs []object.ID
	viewTipSet := make(map[object.ID]bool)
	if view != nil {
		for _, sr := range view.entries {
			if !sr.Unborn && sr.ID.IsSet() && !sr.ID.IsNull() && !viewTipSet[sr.ID] {
				viewTipSet[sr.ID] = true
				viewTipIDs = append(viewTipIDs, sr.ID)
			}
		}
	}
	var allRefTipIDs []object.ID
	if allRefsSnapshot != nil {
		seen := make(map[object.ID]bool, len(allRefsSnapshot.entries))
		for _, sr := range allRefsSnapshot.entries {
			if !sr.Unborn && sr.ID.IsSet() && !sr.ID.IsNull() && !seen[sr.ID] {
				seen[sr.ID] = true
				allRefTipIDs = append(allRefTipIDs, sr.ID)
			}
		}
	}

	var closedFlag *atomic.Bool
	if qcr, ok := compositeObjs.(*quarantineCompositeReader); ok {
		closedFlag = qcr.closed
	} else if sb, ok := object.UnwrapAs[*quarantineCompositeReader](compositeObjs); ok {
		closedFlag = sb.closed
	}

	var cacheMu sync.Mutex
	groupCache := make(map[int][]object.ID)
	var repoCached []object.ID
	var repoCachedOK bool

	return PushObjectSets{
		ArrivedIDs:      slices.Clone(arrivedDistinctIDs),
		ArrivedEntries:  slices.Clone(arrivedEntries),
		ExternalBaseIDs: slices.Clone(externalBaseIDs),
		ConsumedBytes:   consumedBytes,
		newPerGroup: func(ctx context.Context, groupIndex int) ([]object.ID, error) {
			noFetchCtx := promisor.WithoutFetch(ctx)
			if err := noFetchCtx.Err(); err != nil {
				return nil, err
			}
			if groupIndex < 0 || groupIndex >= len(groups) {
				return nil, &InvalidServingPolicyError{
					Service: ServiceReceivePack,
					Field:   "groupIndex",
					Value:   strconv.Itoa(groupIndex),
					Reason:  "groupIndex out of range",
				}
			}
			if closedFlag != nil && closedFlag.Load() {
				return nil, &object.StaleError{Detail: "quarantine composite reader is closed after verdict completion"}
			}
			g := groups[groupIndex]
			if g.New.IsNull() {
				return nil, nil
			}

			cacheMu.Lock()
			if cached, ok := groupCache[groupIndex]; ok {
				out := slices.Clone(cached)
				cacheMu.Unlock()
				return out, nil
			}
			cacheMu.Unlock()

			var out []object.ID
			var err error
			if !g.Old.IsNull() {
				// View-clipped excluded closure of Old:
				if viewTipSet[g.Old] {
					out, err = collectExactObjectDifference(noFetchCtx, compositeObjs, []object.ID{g.New}, []object.ID{g.Old}, objAccel)
				} else {
					checkedCommit, inViewCommits, rErr := isCommitReachableFromViewTips(noFetchCtx, compositeObjs, viewTipIDs, g.Old)
					if rErr != nil {
						return nil, rErr
					}
					if checkedCommit && inViewCommits {
						out, err = collectExactObjectDifference(noFetchCtx, compositeObjs, []object.ID{g.New}, []object.ID{g.Old}, objAccel)
					} else {
						posOrder, _, pErr := collectExactObjectClosure(noFetchCtx, compositeObjs, []object.ID{g.New}, true, objAccel)
						if pErr != nil {
							return nil, pErr
						}
						_, viewSet, vErr := collectExactObjectClosure(noFetchCtx, compositeObjs, viewTipIDs, false, objAccel)
						if vErr != nil {
							return nil, vErr
						}
						_, oldSet, oErr := collectExactObjectClosure(noFetchCtx, compositeObjs, []object.ID{g.Old}, false, objAccel)
						if oErr != nil {
							return nil, oErr
						}
						for _, id := range posOrder {
							if !(oldSet[id] && viewSet[id]) {
								out = append(out, id)
							}
						}
					}
				}
			} else if creationBaseline != nil && view != nil {
				var baseIDs []object.ID
				if fn, ok := creationBaseline.(CreationBaselineFunc); !ok || fn != nil {
					for _, bName := range creationBaseline.ResolveCreationBaselines(g.ResolvedName) {
						if sr, ok := view.Entry(bName); ok && !sr.Unborn && sr.ID.IsSet() && !sr.ID.IsNull() {
							baseIDs = append(baseIDs, sr.ID)
						}
					}
				}
				out, err = collectExactObjectDifference(noFetchCtx, compositeObjs, []object.ID{g.New}, baseIDs, objAccel)
			} else {
				out, err = collectExactObjectDifference(noFetchCtx, compositeObjs, []object.ID{g.New}, nil, objAccel)
			}
			if err != nil {
				return nil, err
			}

			cacheMu.Lock()
			groupCache[groupIndex] = slices.Clone(out)
			cacheMu.Unlock()
			return out, nil
		},
		newForRepository: func(ctx context.Context) ([]object.ID, error) {
			noFetchCtx := promisor.WithoutFetch(ctx)
			if err := noFetchCtx.Err(); err != nil {
				return nil, err
			}
			if closedFlag != nil && closedFlag.Load() {
				return nil, &object.StaleError{Detail: "quarantine composite reader is closed after verdict completion"}
			}
			var newRoots []object.ID
			for _, g := range groups {
				if !g.Refused && !g.New.IsNull() {
					newRoots = append(newRoots, g.New)
				}
			}
			if len(newRoots) == 0 {
				return nil, nil
			}

			cacheMu.Lock()
			if repoCachedOK {
				out := slices.Clone(repoCached)
				cacheMu.Unlock()
				return out, nil
			}
			cacheMu.Unlock()

			out, err := collectExactObjectDifference(noFetchCtx, compositeObjs, newRoots, allRefTipIDs, objAccel)
			if err != nil {
				return nil, err
			}

			cacheMu.Lock()
			repoCached = slices.Clone(out)
			repoCachedOK = true
			cacheMu.Unlock()
			return out, nil
		},
	}
}

func classifyRefusalState(cause error) CommandExecutionState {
	if cause != nil && (errors.Is(cause, ErrPushHookRefused) || errors.Is(cause, ErrVerdictRejected) || errors.Is(cause, ErrNonceBad)) {
		var vre *VerdictRejectedError
		if errors.As(cause, &vre) && vre != nil && (vre.Scope == "alias-conflict" || vre.Scope == "target-type" || vre.Scope == "shallow-update") {
			return CommandStateRejectedBuiltIn
		}
		return CommandStateRejectedVerdict
	}
	return CommandStateRejectedBuiltIn
}

func rejectWholePushBeforePublish(
	noFetchCtx context.Context,
	pw *pktline.Writer,
	format object.Format,
	ver ProtocolVersion,
	pushReq PushRequest,
	_ []PushCommand,
	resolvedCmds []ResolvedPushCommand,
	cmdGroupIdx []int,
	wholeReason string,
	wholeCause error,
	state CommandExecutionState,
	wireLimits WireLimits,
	rec *ReceivePackRecord,
) (ReceivePackRecord, error) {
	redWhole := redactPushClientReason(wholeReason, wholeCause)
	outcomes := make([]PushCommandOutcome, len(resolvedCmds))
	rejections := make([]PushCommandRejection, len(resolvedCmds))
	repCmds := make([]CommandStatusReport, len(resolvedCmds))

	for i, rc := range resolvedCmds {
		st := state
		cReason := redWhole
		cause := wholeCause
		if rc.Refused {
			st = classifyRefusalState(rc.RefusalCause)
			cReason = cmp.Or(rc.ClientReason, redWhole)
			cause = cmp.Or(rc.RefusalCause, wholeCause)
		}
		outcomes[i] = PushCommandOutcome{
			Index:            i,
			Command:          rc.Original,
			ResolvedName:     rc.ResolvedName,
			HasResolved:      rc.HasResolved,
			SymbolicChain:    slices.Clone(rc.SymbolicChain),
			GroupIndex:       cmdGroupIdx[i],
			TakeoverSelected: rc.TakeoverSelected,
			State:            st,
			ClientReason:     cReason,
			Cause:            cause,
		}
		rejections[i] = PushCommandRejection{
			Command:      rc.Original,
			ResolvedName: rc.ResolvedName,
			HasResolved:  rc.HasResolved,
			ClientReason: cReason,
			Cause:        cause,
		}
		repCmds[i] = CommandStatusReport{
			Ref:    rc.Original.Ref,
			OK:     false,
			Reason: sanitizeStatusReason(cReason),
		}
	}
	rec.Commands = outcomes

	if pushReq.Features.ReportStatus || pushReq.Features.ReportStatusV2 {
		if wErr := WritePushReport(noFetchCtx, pw, format, PushReport{
			UnpackStatus: "ok",
			Commands:     repCmds,
		}, pushReq.Features.ReportStatusV2, pushReq.Features.SideBand64k, ver, wireLimits); wErr == nil {
			rec.ReportCompleted = true
		} else {
			rec.ReportDeliveryErr = wErr
		}
	}

	return *rec, &PushRejectedError{
		Phase:      rec.Phase,
		Version:    ver,
		HasVersion: true,
		Rejections: rejections,
		Reason:     redWhole,
		Cause:      wholeCause,
	}
}

func rejectAtomicPreExecution(
	noFetchCtx context.Context,
	pw *pktline.Writer,
	format object.Format,
	ver ProtocolVersion,
	pushReq PushRequest,
	resolvedCmds []ResolvedPushCommand,
	_ []CoalescedCommandGroup,
	cmdGroupIdx []int,
	wireLimits WireLimits,
	rec *ReceivePackRecord,
) (ReceivePackRecord, error) {
	var firstCause error
	for _, rc := range resolvedCmds {
		if rc.Refused && rc.RefusalCause != nil {
			firstCause = rc.RefusalCause
			break
		}
	}

	outcomes := make([]PushCommandOutcome, len(resolvedCmds))
	rejections := make([]PushCommandRejection, len(resolvedCmds))
	repCmds := make([]CommandStatusReport, len(resolvedCmds))

	for i, rc := range resolvedCmds {
		st := CommandStateRejectedAtomic
		cReason := "atomic push failed"
		cause := firstCause
		if rc.Refused {
			st = classifyRefusalState(rc.RefusalCause)
			cReason = cmp.Or(rc.ClientReason, "failed")
			cause = rc.RefusalCause
		}
		outcomes[i] = PushCommandOutcome{
			Index:            i,
			Command:          rc.Original,
			ResolvedName:     rc.ResolvedName,
			HasResolved:      rc.HasResolved,
			SymbolicChain:    slices.Clone(rc.SymbolicChain),
			GroupIndex:       cmdGroupIdx[i],
			TakeoverSelected: rc.TakeoverSelected,
			State:            st,
			ClientReason:     cReason,
			Cause:            cause,
		}
		rejections[i] = PushCommandRejection{
			Command:      rc.Original,
			ResolvedName: rc.ResolvedName,
			HasResolved:  rc.HasResolved,
			ClientReason: cReason,
			Cause:        cause,
		}
		repCmds[i] = CommandStatusReport{
			Ref:    rc.Original.Ref,
			OK:     false,
			Reason: sanitizeStatusReason(cReason),
		}
	}
	rec.Commands = outcomes

	if pushReq.Features.ReportStatus || pushReq.Features.ReportStatusV2 {
		if wErr := WritePushReport(noFetchCtx, pw, format, PushReport{
			UnpackStatus: "ok",
			Commands:     repCmds,
		}, pushReq.Features.ReportStatusV2, pushReq.Features.SideBand64k, ver, wireLimits); wErr == nil {
			rec.ReportCompleted = true
		} else {
			rec.ReportDeliveryErr = wErr
		}
	}

	return *rec, &PushRejectedError{
		Phase:      rec.Phase,
		Version:    ver,
		HasVersion: true,
		Rejections: rejections,
		Reason:     "atomic push failed",
		Cause:      firstCause,
	}
}

func executePostPublishUpdatesAndReport(
	noFetchCtx context.Context,
	pw *pktline.Writer,
	format object.Format,
	ver ProtocolVersion,
	pushReq PushRequest,
	objs object.Reader,
	resolvedCmds []ResolvedPushCommand,
	groups []CoalescedCommandGroup,
	cmdGroupIdx []int,
	certEv CertificateEvidence,
	allowCheckedOutRefs []reference.Name,
	sendBand2 Band2WriterFunc,
	opts ReceivePackOptions,
	rec *ReceivePackRecord,
) (ReceivePackRecord, error) {
	outcomes := make([]PushCommandOutcome, len(resolvedCmds))
	for i, rc := range resolvedCmds {
		outcomes[i] = PushCommandOutcome{
			Index:            i,
			Command:          rc.Original,
			ResolvedName:     rc.ResolvedName,
			HasResolved:      rc.HasResolved,
			SymbolicChain:    slices.Clone(rc.SymbolicChain),
			GroupIndex:       cmdGroupIdx[i],
			TakeoverSelected: rc.TakeoverSelected,
		}
		if rc.Refused {
			outcomes[i].State = classifyRefusalState(rc.RefusalCause)
			outcomes[i].ClientReason = cmp.Or(rc.ClientReason, "failed")
			outcomes[i].Cause = rc.RefusalCause
		}
	}

	setGroupOutcome := func(g CoalescedCommandGroup, st CommandExecutionState, cReason string, cause error, historyRec bool, fellThrough bool, dests []TakeoverDestinationReport) {
		for _, mIdx := range g.MemberIndices {
			outcomes[mIdx].State = st
			outcomes[mIdx].ClientReason = cReason
			outcomes[mIdx].Cause = cause
			outcomes[mIdx].HistoryRecorded = historyRec
			if fellThrough {
				outcomes[mIdx].TakeoverFellThrough = true
			}
			if len(dests) > 0 {
				outcomes[mIdx].TakeoverDestinations = slices.Clone(dests)
			}
		}
	}

	var appliedUpdates []AppliedCoalescedUpdate
	var dominantPostErr error
	atomicAborted := false
	var atomicAbortCause error
	fallThroughGroups := make(map[int]bool)

	// 1. Execute selected takeover groups before ordinary reference updates.
	var selectedGroups []CoalescedCommandGroup
	var selectedCmds []ResolvedPushCommand
	selectedByRef := make(map[reference.Name]int)
	for _, g := range groups {
		if !g.Refused && g.TakeoverSelected {
			selectedByRef[g.ResolvedName] = len(selectedGroups)
			selectedGroups = append(selectedGroups, g)
			for _, mIdx := range g.MemberIndices {
				selectedCmds = append(selectedCmds, resolvedCmds[mIdx])
			}
		}
	}

	if len(selectedGroups) > 0 {
		rec.Phase = "takeover"
		tResults, tErr := opts.Takeover.ExecuteTakeover(noFetchCtx, PushTakeoverRequest{
			Format:                format,
			AuthenticatedUser:     rec.AuthenticatedUser,
			PeerAddress:           rec.PeerAddress,
			RepositoryPath:        rec.RepositoryPath,
			Atomic:                rec.EffectiveAtomic,
			PushOptionsNegotiated: rec.PushOptionsNegotiated,
			PushOptions:           slices.Clone(rec.PushOptions),
			Commands:              selectedCmds,
			Groups:                slices.Clone(selectedGroups),
			Certificate:           certEv,
			Objects:               objs,
			Events:                opts.Events,
			SendBand2:             sendBand2,
		})

		seenSel := make([]bool, len(selectedGroups))
		malformedResult := false
		for _, tr := range tResults {
			sPos, ok := selectedByRef[tr.Ref]
			if !ok || seenSel[sPos] || !tr.Outcome.Valid() || tr.Outcome == TakeoverOutcomeUnknown {
				malformedResult = true
				continue
			}
			seenSel[sPos] = true
			sg := selectedGroups[sPos]
			switch tr.Outcome {
			case TakeoverOutcomeAccepted:
				setGroupOutcome(sg, CommandStateAppliedTakeover, "", nil, false, false, tr.Destinations)
				for _, d := range tr.Destinations {
					if d.HasRef || d.HasOldOID || d.HasNewOID {
						destRef := sg.ResolvedName
						if d.HasRef {
							destRef = d.Ref
						}
						oldID := sg.Old
						if d.HasOldOID {
							oldID = d.OldOID
						}
						newID := sg.New
						if d.HasNewOID {
							newID = d.NewOID
						}
						appliedUpdates = append(appliedUpdates, AppliedCoalescedUpdate{
							Ref:          destRef,
							Old:          oldID,
							New:          newID,
							FromTakeover: true,
						})
					}
				}
			case TakeoverOutcomeRejected:
				rejCause := error(&VerdictRejectedError{
					Scope:    "takeover",
					Commands: []PushCommand{{Old: sg.Old, New: sg.New, Ref: sg.ResolvedName}},
					Reason:   cmp.Or(tr.Reason, "failed"),
				})
				cReason := redactPushClientReason(cmp.Or(tr.Reason, "failed"), rejCause)
				setGroupOutcome(sg, CommandStateRejectedTakeover, cReason, rejCause, false, false, nil)
				if rec.EffectiveAtomic {
					atomicAborted = true
					if atomicAbortCause == nil {
						atomicAbortCause = rejCause
					}
				}
			case TakeoverOutcomeFallThrough:
				fallThroughGroups[sg.GroupIndex] = true
				for _, mIdx := range sg.MemberIndices {
					outcomes[mIdx].TakeoverFellThrough = true
					if len(tr.Destinations) > 0 {
						outcomes[mIdx].TakeoverDestinations = slices.Clone(tr.Destinations)
					}
				}
			}
		}

		allReported := !malformedResult
		for _, s := range seenSel {
			if !s {
				allReported = false
				break
			}
		}

		if tErr != nil || !allReported {
			var phr *PushHookRefusedError
			hookNotStarted := errors.As(tErr, &phr) && phr != nil && phr.NotStarted

			var cause error
			switch {
			case tErr != nil && noFetchCtx.Err() != nil && (errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded)):
				cause = noFetchCtx.Err()
			case tErr != nil && (errors.Is(tErr, ErrProgramRefused) || errors.Is(tErr, ErrPushHookRefused) || errors.Is(tErr, ErrServingFunctionFailed)):
				cause = tErr
			case tErr != nil:
				cause = &ServingFunctionFailedError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "takeover",
					Role:       "PushTakeover",
					Reason:     tErr.Error(),
					Cause:      tErr,
				}
			default:
				cause = &ServingFunctionFailedError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "takeover",
					Role:       "PushTakeover",
					Reason:     "incomplete, unknown, or duplicate takeover command results",
				}
			}

			if hookNotStarted {
				// missing/unstarted hook refuses selected commands as push hook refused,
				// allowing unselected ordinary commands in non-atomic pushes!
				cReason := redactPushClientReason(phr.Reason, phr)
				for sPos, sg := range selectedGroups {
					if !seenSel[sPos] {
						setGroupOutcome(sg, CommandStateRejectedTakeover, cReason, phr, false, false, nil)
					}
				}
			} else {
				// potentially executed unreported commands are unknown, and serving function
				// failed / push hook refused / program refused is retained!
				dominantPostErr = cause
				for sPos, sg := range selectedGroups {
					if !seenSel[sPos] {
						if errors.Is(cause, ErrProgramRefused) {
							setGroupOutcome(sg, CommandStateNotApplied, "hook refused", cause, false, false, nil)
						} else {
							setGroupOutcome(sg, CommandStateOutcomeUnknown, "outcome unknown", cause, false, false, nil)
						}
					}
				}
			}
			if rec.EffectiveAtomic || errors.Is(cause, ErrProgramRefused) || (noFetchCtx.Err() != nil && errors.Is(cause, noFetchCtx.Err())) {
				atomicAborted = true
				if atomicAbortCause == nil {
					atomicAbortCause = cause
				}
			}
		}
	}

	// 2. Fall-through `update` hook checks + ordinary reference batches!
	var ordinaryGroupIndices []int
	for gi, g := range groups {
		if g.Refused {
			continue
		}
		if g.TakeoverSelected && !fallThroughGroups[gi] {
			continue
		}
		if atomicAborted {
			setGroupOutcome(g, CommandStateNotApplied, "atomic push failed", atomicAbortCause, false, fallThroughGroups[gi], nil)
			continue
		}
		if fallThroughGroups[gi] && opts.FallThroughHook != nil {
			if fn, ok := opts.FallThroughHook.(FallThroughUpdateHookFunc); !ok || fn != nil {
				if fErr := opts.FallThroughHook.CheckFallThroughGroup(noFetchCtx, g, certEv, objs, opts.Events, sendBand2); fErr != nil {
					if noFetchCtx.Err() != nil && (errors.Is(fErr, context.Canceled) || errors.Is(fErr, context.DeadlineExceeded)) {
						dominantPostErr = noFetchCtx.Err()
						atomicAborted = true
						atomicAbortCause = dominantPostErr
						setGroupOutcome(g, CommandStateNotApplied, "cancelled", dominantPostErr, false, true, nil)
						continue
					}
					if errors.Is(fErr, ErrProgramRefused) {
						dominantPostErr = fErr
						atomicAborted = true
						atomicAbortCause = fErr
						setGroupOutcome(g, CommandStateNotApplied, "hook refused", fErr, false, true, nil)
						continue
					}
					cReason := redactPushClientReason("hook declined", fErr)
					setGroupOutcome(g, CommandStateRejectedVerdict, cReason, fErr, false, true, nil)
					if rec.EffectiveAtomic {
						atomicAborted = true
						atomicAbortCause = fErr
						// Mark any earlier queued ordinary groups as not applied too!
						for _, prevGI := range ordinaryGroupIndices {
							setGroupOutcome(groups[prevGI], CommandStateRejectedAtomic, "atomic push failed", fErr, false, fallThroughGroups[prevGI], nil)
						}
						ordinaryGroupIndices = nil
					}
					continue
				}
			}
		}
		ordinaryGroupIndices = append(ordinaryGroupIndices, gi)
	}

	if len(ordinaryGroupIndices) > 0 {
		rec.Phase = "update"
		updCtx := noFetchCtx
		committer, hasCommitter := opts.Committer.Get()
		if hasCommitter {
			updCtx = reflog.WithLogMetadata(updCtx, committer, "push")
		}
		if len(allowCheckedOutRefs) > 0 {
			groupViewNames := make(map[reference.Name]bool, len(ordinaryGroupIndices))
			for _, gi := range ordinaryGroupIndices {
				groupViewNames[groups[gi].ResolvedName] = true
			}
			var exempted []reference.Name
			addExempted := func(cand reference.Name) {
				if !cand.IsZero() && !slices.Contains(exempted, cand) {
					exempted = append(exempted, cand)
				}
			}
			for _, r := range allowCheckedOutRefs {
				if r.IsZero() {
					continue
				}
				addExempted(r)
				if !groupViewNames[r] {
					continue
				}
				raw := r.String()
				if opts.Updater != nil {
					if sc, ok := reference.UnwrapAs[reference.Scanner](opts.Updater); ok {
						if slot := reference.ResolveSlotIdentity(sc, raw); slot.FullName != "" {
							addExempted(reference.RawName(slot.FullName))
						}
					} else if sr, ok := reference.UnwrapAs[reference.SlotIdentityResolver](opts.Updater); ok {
						if slot := sr.ResolveSlotIdentity(raw); slot.FullName != "" {
							addExempted(reference.RawName(slot.FullName))
						}
					}
				}
				if opts.AllReferences != nil {
					if slot := reference.ResolveSlotIdentity(opts.AllReferences, raw); slot.FullName != "" {
						addExempted(reference.RawName(slot.FullName))
					}
				}
				if opts.References != nil {
					if slot := reference.ResolveSlotIdentity(opts.References, raw); slot.FullName != "" {
						addExempted(reference.RawName(slot.FullName))
					}
				}
			}
			if len(exempted) > 0 {
				updCtx = reference.WithAllowCheckedOutRefs(updCtx, exempted...)
			}
		}
		hp, hasHP := reflog.HistoryPolicyOf(opts.Updater)

		makeUpdateForGroup := func(g CoalescedCommandGroup) (reference.Update, bool) {
			oldExp := reference.ExpectID(g.Old)
			if g.Old.IsNull() {
				oldExp = reference.ExpectNoRef()
			}
			newSt := reference.SetDirect(g.New)
			if g.New.IsNull() {
				newSt = reference.Delete()
			}
			willLog := false
			if hasCommitter && hasHP && !g.New.IsNull() && g.Old != g.New {
				if okLog, lErr := hp.ShouldLog(updCtx, g.ResolvedName, !g.Old.IsNull()); lErr == nil && okLog {
					willLog = true
				}
			}
			return reference.Update{
				Name:    g.ResolvedName,
				Old:     oldExp,
				New:     newSt,
				NoDeref: true,
			}, willLog
		}

		if rec.EffectiveAtomic {
			updates := make([]reference.Update, len(ordinaryGroupIndices))
			willLogs := make([]bool, len(ordinaryGroupIndices))
			for pos, gi := range ordinaryGroupIndices {
				updates[pos], willLogs[pos] = makeUpdateForGroup(groups[gi])
			}
			bRes, bErr := opts.Updater.Update(updCtx, reference.Batch{
				Updates: updates,
				Partial: false,
			})
			if bErr == nil {
				for pos, gi := range ordinaryGroupIndices {
					g := groups[gi]
					setGroupOutcome(g, CommandStateAppliedOrdinary, "", nil, willLogs[pos], fallThroughGroups[gi], nil)
					appliedUpdates = append(appliedUpdates, AppliedCoalescedUpdate{
						Ref: g.ResolvedName,
						Old: g.Old,
						New: g.New,
					})
				}
			} else {
				if errors.Is(bErr, reference.ErrOutcomeUnknown) && dominantPostErr == nil {
					dominantPostErr = bErr
				} else if noFetchCtx.Err() != nil && (errors.Is(bErr, context.Canceled) || errors.Is(bErr, context.DeadlineExceeded)) && dominantPostErr == nil {
					dominantPostErr = noFetchCtx.Err()
				}
				for pos, gi := range ordinaryGroupIndices {
					g := groups[gi]
					if pos < len(bRes.Outcomes) {
						uo := bRes.Outcomes[pos]
						switch {
						case uo.Applied:
							setGroupOutcome(g, CommandStateAppliedOrdinary, "", nil, willLogs[pos], fallThroughGroups[gi], nil)
							appliedUpdates = append(appliedUpdates, AppliedCoalescedUpdate{
								Ref: g.ResolvedName,
								Old: g.Old,
								New: g.New,
							})
						case errors.Is(uo.Err, reference.ErrOutcomeUnknown) || (errors.Is(bErr, reference.ErrOutcomeUnknown) && !uo.Rejected):
							uCause := cmp.Or(uo.Err, bErr)
							setGroupOutcome(g, CommandStateOutcomeUnknown, "outcome unknown", uCause, false, fallThroughGroups[gi], nil)
							if dominantPostErr == nil {
								dominantPostErr = uCause
							}
						case uo.Rejected || uo.Err != nil:
							setGroupOutcome(g, CommandStateRejectedBatch, redactPushClientReason("", uo.Err), uo.Err, false, fallThroughGroups[gi], nil)
						default:
							setGroupOutcome(g, CommandStateRejectedAtomic, "atomic push failed", bErr, false, fallThroughGroups[gi], nil)
						}
					} else {
						if errors.Is(bErr, reference.ErrOutcomeUnknown) {
							setGroupOutcome(g, CommandStateOutcomeUnknown, "outcome unknown", bErr, false, fallThroughGroups[gi], nil)
						} else if isRefBatchRejectionError(bErr) {
							setGroupOutcome(g, CommandStateRejectedBatch, redactPushClientReason("", bErr), bErr, false, fallThroughGroups[gi], nil)
						} else {
							setGroupOutcome(g, CommandStateNotApplied, "failed to update ref", bErr, false, fallThroughGroups[gi], nil)
							if dominantPostErr == nil {
								dominantPostErr = bErr
							}
						}
					}
				}
			}
		} else {
			// Non-atomic: one batch per eligible coalesced group in first-command order.
			for idx, gi := range ordinaryGroupIndices {
				g := groups[gi]
				u, willLog := makeUpdateForGroup(g)
				_, uErr := opts.Updater.Update(updCtx, reference.Batch{
					Updates: []reference.Update{u},
					Partial: false,
				})
				if uErr == nil {
					setGroupOutcome(g, CommandStateAppliedOrdinary, "", nil, willLog, fallThroughGroups[gi], nil)
					appliedUpdates = append(appliedUpdates, AppliedCoalescedUpdate{
						Ref: g.ResolvedName,
						Old: g.Old,
						New: g.New,
					})
					continue
				}
				if errors.Is(uErr, reference.ErrOutcomeUnknown) {
					setGroupOutcome(g, CommandStateOutcomeUnknown, "outcome unknown", uErr, false, fallThroughGroups[gi], nil)
					if dominantPostErr == nil {
						dominantPostErr = uErr
					}
					continue
				}
				if noFetchCtx.Err() != nil && (errors.Is(uErr, context.Canceled) || errors.Is(uErr, context.DeadlineExceeded)) {
					if dominantPostErr == nil {
						dominantPostErr = noFetchCtx.Err()
					}
					for _, remGI := range ordinaryGroupIndices[idx:] {
						setGroupOutcome(groups[remGI], CommandStateNotApplied, "cancelled", noFetchCtx.Err(), false, fallThroughGroups[remGI], nil)
					}
					break
				}
				if !isRefBatchRejectionError(uErr) && dominantPostErr == nil {
					dominantPostErr = uErr
				}
				setGroupOutcome(g, CommandStateRejectedBatch, redactPushClientReason("", uErr), uErr, false, fallThroughGroups[gi], nil)
			}
		}
	}

	return finishReceivePackOutcomes(
		noFetchCtx, pw, format, ver, pushReq, objs, resolvedCmds, groups, cmdGroupIdx,
		outcomes, appliedUpdates, certEv, sendBand2, opts, rec, dominantPostErr,
	)
}

func isCheckedOutBranchError(err error) bool {
	return matchesErrorTree(err, func(e error) bool {
		marker, ok := e.(interface{ IsCheckedOutBranch() bool })
		return ok && marker.IsCheckedOutBranch()
	})
}

func isPublicationDeniedError(err error) bool {
	return matchesErrorTree(err, func(e error) bool {
		marker, ok := e.(interface{ IsPublicationDenied() bool })
		return ok && marker.IsPublicationDenied()
	})
}

func isUnheldTargetError(err error) bool {
	return matchesErrorTree(err, func(e error) bool {
		marker, ok := e.(interface{ IsUnheldTarget() bool })
		return ok && marker.IsUnheldTarget()
	})
}

func isRefBatchRejectionError(err error) bool {
	return errors.Is(err, reference.ErrWrongOldValue) ||
		errors.Is(err, reference.ErrAlreadyExists) ||
		errors.Is(err, reference.ErrNotExist) ||
		errors.Is(err, reference.ErrNameConflict) ||
		errors.Is(err, reference.ErrCaseConflict) ||
		errors.Is(err, reference.ErrInvalidName) ||
		errors.Is(err, reference.ErrInvalidNewValue) ||
		errors.Is(err, reference.ErrExpectedSymbolic) ||
		errors.Is(err, reference.ErrDuplicateUpdate) ||
		errors.Is(err, reference.ErrHookRefused) ||
		errors.Is(err, reference.ErrLockHeld) ||
		isCheckedOutBranchError(err) ||
		isPublicationDeniedError(err) ||
		isUnheldTargetError(err)
}

func finishReceivePackOutcomes(
	noFetchCtx context.Context,
	pw *pktline.Writer,
	format object.Format,
	ver ProtocolVersion,
	pushReq PushRequest,
	objs object.Reader,
	resolvedCmds []ResolvedPushCommand,
	_ []CoalescedCommandGroup,
	cmdGroupIdx []int,
	outcomes []PushCommandOutcome,
	appliedUpdates []AppliedCoalescedUpdate,
	certEv CertificateEvidence,
	sendBand2 Band2WriterFunc,
	opts ReceivePackOptions,
	rec *ReceivePackRecord,
	dominantPostErr ...error,
) (ReceivePackRecord, error) {
	if outcomes == nil {
		outcomes = make([]PushCommandOutcome, len(resolvedCmds))
		for i, rc := range resolvedCmds {
			outcomes[i] = PushCommandOutcome{
				Index:            i,
				Command:          rc.Original,
				ResolvedName:     rc.ResolvedName,
				HasResolved:      rc.HasResolved,
				SymbolicChain:    slices.Clone(rc.SymbolicChain),
				GroupIndex:       cmdGroupIdx[i],
				TakeoverSelected: rc.TakeoverSelected,
				State:            classifyRefusalState(rc.RefusalCause),
				ClientReason:     cmp.Or(rc.ClientReason, "failed"),
				Cause:            rc.RefusalCause,
			}
		}
	}
	rec.Commands = outcomes

	// 1. Notify once after attempted updates.
	if opts.Notifier != nil {
		if fn, ok := opts.Notifier.(PushNotifierFunc); !ok || fn != nil {
			rec.NotificationInvoked = true
			rec.NotificationErr = opts.Notifier.NotifyPush(noFetchCtx, PushNotification{
				Format:                format,
				AuthenticatedUser:     rec.AuthenticatedUser,
				PeerAddress:           rec.PeerAddress,
				RepositoryPath:        rec.RepositoryPath,
				PushOptionsNegotiated: rec.PushOptionsNegotiated,
				PushOptions:           slices.Clone(rec.PushOptions),
				Certificate:           certEv,
				Outcomes:              slices.Clone(outcomes),
				AppliedUpdates:        slices.Clone(appliedUpdates),
				Objects:               objs,
				Events:                opts.Events,
				SendBand2:             sendBand2,
			})
		}
	}

	// 2. Emit wire status report when negotiated.
	if pushReq.Features.ReportStatus || pushReq.Features.ReportStatusV2 {
		rec.Phase = "report"
		var repCmds []CommandStatusReport
		for _, out := range outcomes {
			if !out.State.Applied() {
				repCmds = append(repCmds, CommandStatusReport{
					Ref:    out.Command.Ref,
					OK:     false,
					Reason: sanitizeStatusReason(cmp.Or(out.ClientReason, "failed")),
				})
				continue
			}
			if pushReq.Features.ReportStatusV2 {
				if len(out.TakeoverDestinations) > 0 {
					for _, d := range out.TakeoverDestinations {
						repCmds = append(repCmds, CommandStatusReport{
							Ref:          out.Command.Ref,
							OK:           true,
							OptionRef:    d.Ref,
							HasOptionRef: d.HasRef,
							OldOID:       d.OldOID,
							HasOldOID:    d.HasOldOID,
							NewOID:       d.NewOID,
							HasNewOID:    d.HasNewOID,
							ForcedUpdate: d.ForcedUpdate,
						})
					}
					continue
				}
				if out.HasResolved && out.ResolvedName != out.Command.Ref {
					repCmds = append(repCmds, CommandStatusReport{
						Ref:          out.Command.Ref,
						OK:           true,
						OptionRef:    out.ResolvedName,
						HasOptionRef: true,
					})
					continue
				}
			}
			repCmds = append(repCmds, CommandStatusReport{
				Ref: out.Command.Ref,
				OK:  true,
			})
		}
		if wErr := WritePushReport(noFetchCtx, pw, format, PushReport{
			UnpackStatus: "ok",
			Commands:     repCmds,
		}, pushReq.Features.ReportStatusV2, pushReq.Features.SideBand64k, ver, opts.Limits.Wire); wErr == nil {
			rec.ReportCompleted = true
		} else {
			rec.ReportDeliveryErr = wErr
		}
	}

	var domErr error
	if len(dominantPostErr) > 0 {
		domErr = dominantPostErr[0]
	}
	if domErr != nil {
		return *rec, domErr
	}

	var rejections []PushCommandRejection
	for _, out := range outcomes {
		if !out.State.Applied() {
			rejections = append(rejections, PushCommandRejection{
				Command:      out.Command,
				ResolvedName: out.ResolvedName,
				HasResolved:  out.HasResolved,
				ClientReason: out.ClientReason,
				Cause:        out.Cause,
			})
		}
	}
	if len(rejections) > 0 {
		return *rec, &PushRejectedError{
			Phase:      rec.Phase,
			Version:    ver,
			HasVersion: true,
			Rejections: rejections,
		}
	}
	if rec.ReportDeliveryErr != nil {
		return *rec, rec.ReportDeliveryErr
	}
	rec.Phase = "done"
	return *rec, nil
}
