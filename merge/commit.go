package merge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// LazyTree constructs a lazy [object.Tree] handle for id bound to r.
func LazyTree(id object.ID, r object.Reader) (object.Tree, error) {
	if r == nil {
		return nil, &object.InvalidLookupArgumentError{ID: id}
	}
	obj, err := object.NewLazyObject(id, object.KindTree, nil, r)
	if err != nil {
		return nil, err
	}
	return obj.(object.Tree), nil
}

// LazyCommits constructs lazy [object.Commit] handles for ids bound to r.
func LazyCommits(r object.Reader, ids ...object.ID) ([]object.Commit, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]object.Commit, len(ids))
	for i, id := range ids {
		if r == nil {
			return nil, &object.InvalidLookupArgumentError{ID: id}
		}
		obj, err := object.NewLazyObject(id, object.KindCommit, nil, r)
		if err != nil {
			return nil, err
		}
		out[i] = obj.(object.Commit)
	}
	return out, nil
}

// Actor specifies an author, committer, tagger, or reflog actor with an
// optional recorded timestamp.
//
// When When is nil, the recorded timestamp is obtained from the supplied
// [object.Clock]; when When is non-nil (including Unix epoch 0), `*When` is
// used directly.
type Actor struct {
	Name  string
	Email string
	When  *object.RecordedTime
}

// ActorFromIdentity wraps a complete [object.Identity] (including its When
// timestamp) as an [*Actor].
func ActorFromIdentity(id object.Identity) *Actor {
	when := id.When
	return &Actor{
		Name:  id.Name,
		Email: id.Email,
		When:  &when,
	}
}

// IdentityResolver resolves an omitted actor identity for role.
type IdentityResolver interface {
	ResolveIdentity(ctx context.Context, role IdentityRole) (Actor, error)
}

// IdentityResolverFunc adapts an ordinary function to [IdentityResolver].
type IdentityResolverFunc func(ctx context.Context, role IdentityRole) (Actor, error)

// ResolveIdentity invokes f(ctx, role), or fails with [ErrInvalidCommitOptions]
// when f is nil.
func (f IdentityResolverFunc) ResolveIdentity(ctx context.Context, role IdentityRole) (Actor, error) {
	if ctx == nil {
		panic("merge: nil context.Context in IdentityResolverFunc.ResolveIdentity is misuse")
	}
	if f == nil {
		return Actor{}, &InvalidCommitOptionsError{
			Option: "IdentityResolver",
			Reason: "nil IdentityResolverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return Actor{}, err
	}
	return f(ctx, role)
}

// ProgramPermissionChecker gates execution of external hook or strategy
// subprocesses without affecting caller-provided in-process Go functions.
type ProgramPermissionChecker interface {
	CheckProgramPermission(ctx context.Context, program string, role string) error
}

// ProgramPermissionCheckerFunc adapts an ordinary function to
// [ProgramPermissionChecker].
type ProgramPermissionCheckerFunc func(ctx context.Context, program string, role string) error

// CheckProgramPermission invokes f(ctx, program, role), or refuses with
// [ErrProgramRefused] when f is nil.
func (f ProgramPermissionCheckerFunc) CheckProgramPermission(ctx context.Context, program string, role string) error {
	if ctx == nil {
		panic("merge: nil context.Context in ProgramPermissionCheckerFunc.CheckProgramPermission is misuse")
	}
	if f == nil {
		return &ProgramRefusedError{
			Program: program,
			Role:    role,
			Reason:  "nil ProgramPermissionCheckerFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(ctx, program, role)
}

// ExternalProgramHook is optionally implemented by hook adapters backed by an
// external executable or script so [CreateCommit] and [PrepareCommit] verify
// [ProgramPermissionChecker] before running (and, for post-publication hooks,
// before persisting objects) while leaving pure Go callbacks unrestricted.
type ExternalProgramHook interface {
	ProgramName() string
}

// MessageProvenance identifies how initial commit message bytes were supplied
// to `prepare-commit-msg`.
type MessageProvenance string

const (
	// ProvenanceMessage corresponds to an explicit caller message (`"message"`).
	ProvenanceMessage MessageProvenance = "message"
	// ProvenanceTemplate corresponds to a message template (`"template"`).
	ProvenanceTemplate MessageProvenance = "template"
	// ProvenanceMerge corresponds to a prepared merge message (`"merge"`).
	ProvenanceMerge MessageProvenance = "merge"
	// ProvenanceSquash corresponds to a prepared squash message (`"squash"`).
	ProvenanceSquash MessageProvenance = "squash"
	// ProvenanceCommit corresponds to a reused or amended commit (`"commit"`).
	ProvenanceCommit MessageProvenance = "commit"
)

// Valid reports whether p is empty or a defined [MessageProvenance].
func (p MessageProvenance) Valid() bool {
	switch p {
	case "", ProvenanceMessage, ProvenanceTemplate, ProvenanceMerge, ProvenanceSquash, ProvenanceCommit:
		return true
	default:
		return false
	}
}

// String returns the canonical wire string of p.
func (p MessageProvenance) String() string { return string(p) }

// HookContext provides immutable commit metadata to commit hooks.
type HookContext struct {
	Tree           object.ID
	Parents        []object.ID
	Author         object.Identity
	Committer      object.Identity
	ContextKind    CommitContextKind
	Provenance     MessageProvenance
	SourceCommitID object.ID
}

// PreCommitHook validates commit preconditions before message assembly.
type PreCommitHook interface {
	RunPreCommit(ctx context.Context, hctx HookContext) ([]byte, error)
}

// PreCommitHookFunc adapts an ordinary function to [PreCommitHook].
type PreCommitHookFunc func(ctx context.Context, hctx HookContext) ([]byte, error)

// RunPreCommit invokes f(ctx, hctx).
func (f PreCommitHookFunc) RunPreCommit(ctx context.Context, hctx HookContext) ([]byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PreCommitHookFunc.RunPreCommit is misuse")
	}
	if f == nil {
		return nil, &InvalidCommitOptionsError{Option: "Hooks.PreCommit", Reason: "nil PreCommitHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, hctx)
}

// PrepareCommitMsgHook inspects and optionally replaces assembled commit
// message bytes.
type PrepareCommitMsgHook interface {
	RunPrepareCommitMsg(ctx context.Context, hctx HookContext, msg []byte) (replacement []byte, output []byte, err error)
}

// PrepareCommitMsgHookFunc adapts an ordinary function to [PrepareCommitMsgHook].
type PrepareCommitMsgHookFunc func(ctx context.Context, hctx HookContext, msg []byte) ([]byte, []byte, error)

// RunPrepareCommitMsg invokes f(ctx, hctx, msg).
func (f PrepareCommitMsgHookFunc) RunPrepareCommitMsg(ctx context.Context, hctx HookContext, msg []byte) ([]byte, []byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PrepareCommitMsgHookFunc.RunPrepareCommitMsg is misuse")
	}
	if f == nil {
		return nil, nil, &InvalidCommitOptionsError{Option: "Hooks.PrepareCommitMsg", Reason: "nil PrepareCommitMsgHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return f(ctx, hctx, msg)
}

// CommitMsgHook validates and optionally replaces commit message bytes before
// final cleanup.
type CommitMsgHook interface {
	RunCommitMsg(ctx context.Context, hctx HookContext, msg []byte) (replacement []byte, output []byte, err error)
}

// CommitMsgHookFunc adapts an ordinary function to [CommitMsgHook].
type CommitMsgHookFunc func(ctx context.Context, hctx HookContext, msg []byte) ([]byte, []byte, error)

// RunCommitMsg invokes f(ctx, hctx, msg).
func (f CommitMsgHookFunc) RunCommitMsg(ctx context.Context, hctx HookContext, msg []byte) ([]byte, []byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in CommitMsgHookFunc.RunCommitMsg is misuse")
	}
	if f == nil {
		return nil, nil, &InvalidCommitOptionsError{Option: "Hooks.CommitMsg", Reason: "nil CommitMsgHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return f(ctx, hctx, msg)
}

// PostCommitHook receives the published commit ID and outcome summary after
// reference publication.
type PostCommitHook interface {
	RunPostCommit(ctx context.Context, hctx HookContext, commitID object.ID) ([]byte, error)
}

// PostCommitHookFunc adapts an ordinary function to [PostCommitHook].
type PostCommitHookFunc func(ctx context.Context, hctx HookContext, commitID object.ID) ([]byte, error)

// RunPostCommit invokes f(ctx, hctx, commitID).
func (f PostCommitHookFunc) RunPostCommit(ctx context.Context, hctx HookContext, commitID object.ID) ([]byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PostCommitHookFunc.RunPostCommit is misuse")
	}
	if f == nil {
		return nil, &InvalidCommitOptionsError{Option: "Hooks.PostCommit", Reason: "nil PostCommitHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, hctx, commitID)
}

// RewritePair records one `(OldID, NewID)` commit rewrite for `post-rewrite`
// notification.
type RewritePair struct {
	OldID object.ID
	NewID object.ID
}

// PostRewriteHook receives `"amend"` or `"rebase"` rewrite pairs after a
// rewrite concludes.
type PostRewriteHook interface {
	RunPostRewrite(ctx context.Context, cause string, pairs []RewritePair) ([]byte, error)
}

// PostRewriteHookFunc adapts an ordinary function to [PostRewriteHook].
type PostRewriteHookFunc func(ctx context.Context, cause string, pairs []RewritePair) ([]byte, error)

// RunPostRewrite invokes f(ctx, cause, pairs).
func (f PostRewriteHookFunc) RunPostRewrite(ctx context.Context, cause string, pairs []RewritePair) ([]byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PostRewriteHookFunc.RunPostRewrite is misuse")
	}
	if f == nil {
		return nil, &InvalidCommitOptionsError{Option: "Hooks.PostRewrite", Reason: "nil PostRewriteHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, cause, pairs)
}

// CommitHooks bundles optional pre- and post-publication commit hooks and
// explicit per-role skip flags.
type CommitHooks struct {
	PreCommit            PreCommitHook
	PrepareCommitMsg     PrepareCommitMsgHook
	CommitMsg            CommitMsgHook
	PostCommit           PostCommitHook
	PostRewrite          PostRewriteHook
	SkipPreCommit        bool
	SkipPrepareCommitMsg bool
	SkipCommitMsg        bool
	SkipPostCommit       bool
	SkipPostRewrite      bool
}

// AMHookContext provides immutable mail and step context to `am` hooks.
type AMHookContext struct {
	Ordinal        int
	StepPosition   int
	Author         object.Identity
	Subject        string
	MessageID      string
	Tree           object.ID
	ParentID       object.ID
	Ref            reference.Name
	HistoryMessage string
}

// ApplypatchMsgHook inspects and optionally replaces assembled mail commit
// message bytes before patch application.
type ApplypatchMsgHook interface {
	RunApplypatchMsg(ctx context.Context, hctx AMHookContext, msg []byte) (replacement []byte, output []byte, err error)
}

// ApplypatchMsgHookFunc adapts an ordinary function to [ApplypatchMsgHook].
type ApplypatchMsgHookFunc func(ctx context.Context, hctx AMHookContext, msg []byte) ([]byte, []byte, error)

// RunApplypatchMsg invokes f(ctx, hctx, msg).
func (f ApplypatchMsgHookFunc) RunApplypatchMsg(ctx context.Context, hctx AMHookContext, msg []byte) ([]byte, []byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in ApplypatchMsgHookFunc.RunApplypatchMsg is misuse")
	}
	if f == nil {
		return nil, nil, &InvalidCommitOptionsError{Option: "AMHooks.ApplypatchMsg", Reason: "nil ApplypatchMsgHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return f(ctx, hctx, msg)
}

// PreApplypatchHook validates an applied mail step after clean patch
// installation and before commit creation.
type PreApplypatchHook interface {
	RunPreApplypatch(ctx context.Context, hctx AMHookContext) ([]byte, error)
}

// PreApplypatchHookFunc adapts an ordinary function to [PreApplypatchHook].
type PreApplypatchHookFunc func(ctx context.Context, hctx AMHookContext) ([]byte, error)

// RunPreApplypatch invokes f(ctx, hctx).
func (f PreApplypatchHookFunc) RunPreApplypatch(ctx context.Context, hctx AMHookContext) ([]byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PreApplypatchHookFunc.RunPreApplypatch is misuse")
	}
	if f == nil {
		return nil, &InvalidCommitOptionsError{Option: "AMHooks.PreApplypatch", Reason: "nil PreApplypatchHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, hctx)
}

// PostApplypatchHook receives the published commit ID and update summary after
// a successful `am` commit publication or sequence finalization.
type PostApplypatchHook interface {
	RunPostApplypatch(ctx context.Context, hctx AMHookContext, commitID object.ID) ([]byte, error)
}

// PostApplypatchHookFunc adapts an ordinary function to [PostApplypatchHook].
type PostApplypatchHookFunc func(ctx context.Context, hctx AMHookContext, commitID object.ID) ([]byte, error)

// RunPostApplypatch invokes f(ctx, hctx, commitID).
func (f PostApplypatchHookFunc) RunPostApplypatch(ctx context.Context, hctx AMHookContext, commitID object.ID) ([]byte, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PostApplypatchHookFunc.RunPostApplypatch is misuse")
	}
	if f == nil {
		return nil, &InvalidCommitOptionsError{Option: "AMHooks.PostApplypatch", Reason: "nil PostApplypatchHookFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, hctx, commitID)
}

// AMHooks bundles optional `applypatch-msg`, `pre-applypatch`, and
// `post-applypatch` hooks and explicit per-role skip flags.
type AMHooks struct {
	ApplypatchMsg      ApplypatchMsgHook
	PreApplypatch      PreApplypatchHook
	PostApplypatch     PostApplypatchHook
	SkipApplypatchMsg  bool
	SkipPreApplypatch  bool
	SkipPostApplypatch bool
}

// ValidateAMHooks rejects nil `*Func` adapter values inside hooks.
func ValidateAMHooks(hooks AMHooks) error {
	if fn, ok := hooks.ApplypatchMsg.(ApplypatchMsgHookFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "AMHooks.ApplypatchMsg", Reason: "nil ApplypatchMsgHookFunc"}
	}
	if fn, ok := hooks.PreApplypatch.(PreApplypatchHookFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "AMHooks.PreApplypatch", Reason: "nil PreApplypatchHookFunc"}
	}
	if fn, ok := hooks.PostApplypatch.(PostApplypatchHookFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "AMHooks.PostApplypatch", Reason: "nil PostApplypatchHookFunc"}
	}
	return nil
}

// CheckExternalProgramPermission verifies [ProgramPermissionChecker] for an
// [ExternalProgramHook] before external program execution or post-publication
// preflight.
func CheckExternalProgramPermission(ctx context.Context, checker ProgramPermissionChecker, ext ExternalProgramHook, role HookRole) error {
	if ctx == nil {
		panic("merge: nil context.Context in CheckExternalProgramPermission is misuse")
	}
	if ext == nil {
		return nil
	}
	prog := ext.ProgramName()
	if checker == nil {
		return &ProgramRefusedError{
			Program: prog,
			Role:    role.String(),
			Reason:  "program execution requires a ProgramPermissionChecker",
		}
	}
	if err := checker.CheckProgramPermission(ctx, prog, role.String()); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if errors.Is(err, ErrProgramRefused) {
			return err
		}
		return &ProgramRefusedError{
			Program: prog,
			Role:    role.String(),
			Reason:  err.Error(),
			Cause:   err,
		}
	}
	return nil
}

// HookReport records the execution or skip outcome of one hook slot.
type HookReport struct {
	Role    HookRole
	Ran     bool
	Skipped bool
	Output  []byte
	Err     error
}

// CommitEvent describes one observable step emitted to a [CommitEventSink].
type CommitEvent struct {
	Phase   CommitPhase
	Message string
	ID      object.ID
}

// CommitEventSink receives optional commit lifecycle events.
type CommitEventSink interface {
	OnCommitEvent(event CommitEvent)
}

// CommitEventSinkFunc adapts an ordinary function to [CommitEventSink].
type CommitEventSinkFunc func(event CommitEvent)

// OnCommitEvent invokes f(event) when f is non-nil.
func (f CommitEventSinkFunc) OnCommitEvent(event CommitEvent) {
	if f == nil {
		return
	}
	f(event)
}

// EncodingRepairNotice reports that invalid UTF-8 bytes in the unsigned commit
// payload were repaired to Latin-1 UTF-8 code points.
type EncodingRepairNotice struct {
	OriginalMessage []byte
	RepairedPayload []byte
}

// PrepareCommitRequest configures independent in-memory commit preparation
// without requiring a writable object store or target reference.
type PrepareCommitRequest struct {
	Format            object.Format
	Tree              object.Tree
	Parents           []object.Commit
	AmendCommit       object.Commit
	ResetAuthor       bool
	Author            *Actor
	Committer         *Actor
	IdentityResolver  IdentityResolver
	Clock             object.Clock
	Message           []byte
	Provenance        MessageProvenance
	SourceCommitID    object.ID
	FixupMessage      bool
	CleanupMode       CleanupMode
	CommentPrefix     string
	Cleanup           MessageCleanup
	Signoff           bool
	Encoding          string
	RepairUTF8        bool
	ExtraHeaders      []object.Header
	Signer            signature.Signer
	SignatureFormats  []signature.Format
	AllowEmpty        bool
	AllowEmptyMessage bool
	NoVerify          bool
	Context           CommitContextKind
	Hooks             CommitHooks
	ProgramPermission ProgramPermissionChecker
	Events            CommitEventSink
}

// DefaultPrepareCommitRequest returns default commit preparation options:
// `CleanupDefault` (resolving to `whitespace`), comment prefix `"#"`, and both
// `AllowEmpty` and `AllowEmptyMessage` `false`.
func DefaultPrepareCommitRequest() PrepareCommitRequest {
	return PrepareCommitRequest{
		CleanupMode:   CleanupDefault,
		CommentPrefix: "#",
	}
}

// PreparedCommit holds the result of [PrepareCommit].
type PreparedCommit struct {
	Commit           object.Commit
	Author           object.Identity
	Committer        object.Identity
	FinalMessage     []byte
	Context          CommitContextKind
	Provenance       MessageProvenance
	SourceCommitID   object.ID
	HookReports      []HookReport
	EncodingRepair   *EncodingRepairNotice
	Signed           bool
	DualSignedCompat object.ID
}

// ID returns the built commit's object ID.
func (p PreparedCommit) ID() object.ID {
	if p.Commit == nil {
		return object.ID{}
	}
	return p.Commit.ID()
}

// StagedCommitResult holds the result of [PrepareAndPersistCommit]: the
// prepared commit together with its object-persistence summary and any derived
// hash-translation pairs, without applying a reference update.
type StagedCommitResult struct {
	Prepared         PreparedCommit
	Persisted        []PersistedObject
	TranslationPairs []translate.Pair
}

// Expect wraps exp as a non-nil `*reference.Expectation` for
// [CreateCommitRequest] or [CreateTagRequest].
func Expect(exp reference.Expectation) *reference.Expectation {
	return &exp
}

// CreateCommitRequest configures full commit preparation, persistence, and
// reference publication.
type CreateCommitRequest struct {
	Prepare                PrepareCommitRequest
	Ref                    reference.Name
	Expectation            *reference.Expectation
	NoDeref                bool
	HistoryMode            reflog.HistoryMode
	HistoryActor           *Actor
	ReflogActionOverride   string
	ExplicitHistoryMessage string
}

// DefaultCreateCommitRequest returns a [CreateCommitRequest] initialized with
// [DefaultPrepareCommitRequest] and `HistoryMode: reflog.HistoryDisabled`
// (deferring reflog creation to any configured store [reflog.HistoryPolicy] or
// [reflog.WithRecordHistory] unless explicitly overridden).
func DefaultCreateCommitRequest() CreateCommitRequest {
	return CreateCommitRequest{
		Prepare: DefaultPrepareCommitRequest(),
	}
}

// CommitResult holds the completed result of [CreateCommit].
type CommitResult struct {
	Prepared         PreparedCommit
	Persisted        []PersistedObject
	TranslationPairs []translate.Pair
	BatchResult      reflog.BatchResult
	PostHookReports  []HookReport
}

// ID returns the published commit's object ID.
func (r CommitResult) ID() object.ID {
	return r.Prepared.ID()
}

func emitCommitEvent(sink CommitEventSink, phase CommitPhase, msg string, id object.ID) {
	if sink != nil {
		sink.OnCommitEvent(CommitEvent{Phase: phase, Message: msg, ID: id})
	}
}

func wrapCommitOpErr(
	phase CommitPhase,
	input string,
	hook HookRole,
	builtID object.ID,
	persistence PersistenceStatus,
	persisted []PersistedObject,
	batch BatchStatus,
	err error,
) error {
	if err == nil {
		return nil
	}
	var existing *CommitOperationError
	if errors.As(err, &existing) && existing != nil {
		return err
	}
	return &CommitOperationError{
		Phase:       phase,
		Input:       input,
		Hook:        hook,
		BuiltID:     builtID,
		Persistence: persistence,
		Persisted:   slices.Clone(persisted),
		Batch:       batch,
		Cause:       err,
	}
}

func checkExternalHookPermission(ctx context.Context, checker ProgramPermissionChecker, hook any, role HookRole) error {
	ext, ok := hook.(ExternalProgramHook)
	if !ok {
		return nil
	}
	return CheckExternalProgramPermission(ctx, checker, ext, role)
}

func resolveActorIdentity(
	ctx context.Context,
	explicit *Actor,
	role IdentityRole,
	resolver IdentityResolver,
	clock object.Clock,
) (object.Identity, error) {
	var act Actor
	if explicit != nil {
		act = *explicit
	} else {
		if resolver == nil {
			return object.Identity{}, &NoIdentityError{
				Role:   role,
				Reason: "identity omitted and no IdentityResolver supplied",
			}
		}
		var err error
		act, err = resolver.ResolveIdentity(ctx, role)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return object.Identity{}, err
			}
			if errors.Is(err, ErrNoIdentity) {
				return object.Identity{}, err
			}
			return object.Identity{}, &NoIdentityError{
				Role:   role,
				Reason: err.Error(),
				Cause:  err,
			}
		}
	}

	var when object.RecordedTime
	if act.When != nil {
		when = *act.When
	} else {
		if clock == nil {
			return object.Identity{}, &InvalidCommitOptionsError{
				Option: "Clock",
				Reason: fmt.Sprintf("omitted %s timestamp requires a non-nil Clock", role),
			}
		}
		now := clock.Now()
		_, zoneSec := now.Zone()
		when = object.RecordedTime{
			Seconds:       now.Unix(),
			OffsetMinutes: int16(zoneSec / 60),
		}
	}
	return object.Identity{
		Name:  act.Name,
		Email: act.Email,
		When:  when,
	}, nil
}

func validatePrepareRequestUpfront(
	objs object.Reader,
	req PrepareCommitRequest,
	inferredFormat *object.Format,
) error {
	if req.Format.Valid() {
		if !inferredFormat.Valid() {
			*inferredFormat = req.Format
		} else if *inferredFormat != req.Format {
			return &object.FormatMismatchError{Expected: *inferredFormat, Actual: req.Format}
		}
	} else if req.Format != object.FormatUnset {
		return &object.InvalidIDError{Format: req.Format}
	}

	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			if !inferredFormat.Valid() {
				*inferredFormat = f.Format()
			} else if *inferredFormat != f.Format() {
				return &object.FormatMismatchError{Expected: *inferredFormat, Actual: f.Format()}
			}
		}
	}

	if req.Tree == nil {
		return &InvalidCommitOptionsError{Option: "Tree", Reason: "commit tree must not be nil"}
	}
	tf := req.Tree.Format()
	if !tf.Valid() {
		return &object.InvalidIDError{Format: tf}
	}
	if !inferredFormat.Valid() {
		*inferredFormat = tf
	} else if tf != *inferredFormat {
		return &object.FormatMismatchError{Expected: *inferredFormat, Actual: tf, ID: req.Tree.ID()}
	}
	if req.Tree.ID().IsAbsent() {
		return &object.InvalidLookupArgumentError{ID: req.Tree.ID()}
	}
	if req.Tree.Kind() != object.KindTree {
		return &object.UnexpectedObjectTypeError{ID: req.Tree.ID(), Expected: object.KindTree, Actual: req.Tree.Kind()}
	}

	if req.AmendCommit != nil {
		if len(req.Parents) > 0 {
			return &InvalidCommitOptionsError{
				Option: "Parents",
				Reason: "explicit Parents cannot be combined with AmendCommit",
			}
		}
		if req.Context != CommitContextOrdinary && req.Context != CommitContextAmend {
			return &InvalidCommitOptionsError{
				Option: "Context",
				Value:  req.Context.String(),
				Reason: "inconsistent commit context for AmendCommit",
			}
		}
		if err := admitCommitArg(objs, req.AmendCommit, inferredFormat, "AmendCommit"); err != nil {
			if errors.Is(err, ErrInvalidMergeOptions) {
				return &InvalidCommitOptionsError{Option: "AmendCommit", Reason: err.Error(), Cause: err}
			}
			return err
		}
	}

	for i, p := range req.Parents {
		optName := fmt.Sprintf("Parents[%d]", i)
		if p == nil {
			return &InvalidCommitOptionsError{Option: optName, Reason: "parent commit must not be nil"}
		}
		if err := admitCommitArg(objs, p, inferredFormat, optName); err != nil {
			return err
		}
	}

	if !inferredFormat.Valid() {
		return &InvalidCommitOptionsError{Option: "Format", Reason: "unable to determine hash format"}
	}
	if !req.CleanupMode.Valid() {
		return &InvalidCommitOptionsError{
			Option: "CleanupMode",
			Value:  req.CleanupMode.String(),
			Reason: "unknown commit cleanup mode",
		}
	}
	if req.CleanupMode == CleanupStrip || req.CleanupMode == CleanupScissors {
		if err := ValidateCommentPrefix(req.CommentPrefix); err != nil {
			return err
		}
	} else if req.CommentPrefix != "" {
		if err := ValidateCommentPrefix(req.CommentPrefix); err != nil {
			return err
		}
	}
	if !req.Context.Valid() {
		return &InvalidCommitOptionsError{
			Option: "Context",
			Value:  req.Context.String(),
			Reason: "unknown commit context",
		}
	}
	if !req.Provenance.Valid() {
		return &InvalidCommitOptionsError{
			Option: "Provenance",
			Value:  req.Provenance.String(),
			Reason: "unknown message provenance",
		}
	}
	if req.SourceCommitID.IsSet() && req.SourceCommitID.Format() != *inferredFormat {
		return &object.FormatMismatchError{Expected: *inferredFormat, Actual: req.SourceCommitID.Format(), ID: req.SourceCommitID}
	}

	if fn, ok := req.Cleanup.(MessageCleanupFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "Cleanup", Reason: "nil MessageCleanupFunc"}
	}
	if fn, ok := req.IdentityResolver.(IdentityResolverFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "IdentityResolver", Reason: "nil IdentityResolverFunc"}
	}
	if fn, ok := req.ProgramPermission.(ProgramPermissionCheckerFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "ProgramPermission", Reason: "nil ProgramPermissionCheckerFunc"}
	}
	if fn, ok := req.Signer.(signature.SignerFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "Signer", Reason: "nil SignerFunc"}
	}
	if len(req.SignatureFormats) > 0 {
		if err := signature.ValidateFormats(req.SignatureFormats...); err != nil {
			return err
		}
	}
	if fn, ok := req.Hooks.PreCommit.(PreCommitHookFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "Hooks.PreCommit", Reason: "nil PreCommitHookFunc"}
	}
	if fn, ok := req.Hooks.PrepareCommitMsg.(PrepareCommitMsgHookFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "Hooks.PrepareCommitMsg", Reason: "nil PrepareCommitMsgHookFunc"}
	}
	if fn, ok := req.Hooks.CommitMsg.(CommitMsgHookFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "Hooks.CommitMsg", Reason: "nil CommitMsgHookFunc"}
	}
	if fn, ok := req.Hooks.PostCommit.(PostCommitHookFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "Hooks.PostCommit", Reason: "nil PostCommitHookFunc"}
	}
	if fn, ok := req.Hooks.PostRewrite.(PostRewriteHookFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "Hooks.PostRewrite", Reason: "nil PostRewriteHookFunc"}
	}
	return nil
}

// PrepareCommit validates, cleans, hook-checks, builds, and optionally signs an
// in-memory [object.Commit] without persisting objects or updating references.
func PrepareCommit(
	ctx context.Context,
	objs object.Reader,
	req PrepareCommitRequest,
) (PreparedCommit, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PrepareCommit is misuse")
	}
	return prepareCommitInternal(ctx, objs, nil, req, PersistenceNotSelected, BatchNotSelected)
}

func prepareCommitInternal(
	ctx context.Context,
	objs object.Reader,
	persisterForTranslate object.Persister,
	req PrepareCommitRequest,
	pStatus PersistenceStatus,
	bStatus BatchStatus,
) (PreparedCommit, error) {
	var format object.Format
	if err := validatePrepareRequestUpfront(objs, req, &format); err != nil {
		return PreparedCommit{}, wrapCommitOpErr(PhaseValidate, "options", "", object.ID{}, pStatus, nil, bStatus, err)
	}
	if err := ctx.Err(); err != nil {
		return PreparedCommit{}, wrapCommitOpErr(PhaseValidate, "context", "", object.ID{}, pStatus, nil, bStatus, err)
	}

	effContext := req.Context
	parents := slices.Clone(req.Parents)
	authorReq := req.Author
	msgBytes := bytes.Clone(req.Message)
	provenance := req.Provenance
	srcCommitID := req.SourceCommitID
	extraHeaders := slices.Clone(req.ExtraHeaders)

	if req.AmendCommit != nil {
		effContext = CommitContextAmend
		amendC := bindRealCommitIfUnbound(req.AmendCommit, objs)
		oldParents, err := amendC.Parents(ctx)
		if err != nil {
			return PreparedCommit{}, wrapCommitOpErr(PhaseAmendLoad, "AmendCommit.Parents", "", object.ID{}, pStatus, nil, bStatus, object.AttachSourceErrorID(amendC.ID(), err))
		}
		parents = oldParents
		if !req.ResetAuthor && authorReq == nil {
			oldAuthor, aErr := amendC.Author(ctx)
			if aErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhaseAmendLoad, "AmendCommit.Author", "", object.ID{}, pStatus, nil, bStatus, object.AttachSourceErrorID(amendC.ID(), aErr))
			}
			authorReq = ActorFromIdentity(oldAuthor)
		}
		if req.Message == nil {
			rawMsg, mErr := object.ReadCommitMessageBytes(ctx, amendC)
			if mErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhaseAmendLoad, "AmendCommit.Message", "", object.ID{}, pStatus, nil, bStatus, mErr)
			}
			msgBytes = rawMsg
			if provenance == "" {
				provenance = ProvenanceCommit
			}
		}
		if !srcCommitID.IsSet() {
			srcCommitID = amendC.ID()
		}
		oldHeaders, hErr := amendC.ExtraHeaders(ctx)
		if hErr != nil {
			return PreparedCommit{}, wrapCommitOpErr(PhaseAmendLoad, "AmendCommit.ExtraHeaders", "", object.ID{}, pStatus, nil, bStatus, object.AttachSourceErrorID(amendC.ID(), hErr))
		}
		var kept []object.Header
		for _, h := range oldHeaders {
			if h.Name == "gpgsig" || h.Name == "gpgsig-sha256" {
				continue
			}
			kept = append(kept, h)
		}
		extraHeaders = append(kept, extraHeaders...)
	} else if effContext == CommitContextOrdinary && len(parents) == 0 {
		effContext = CommitContextInitial
	}

	if provenance == "" {
		provenance = ProvenanceMessage
	}

	// Resolve Author and Committer identities and recorded timestamps.
	author, err := resolveActorIdentity(ctx, authorReq, IdentityAuthor, req.IdentityResolver, req.Clock)
	if err != nil {
		return PreparedCommit{}, wrapCommitOpErr(PhaseIdentity, "Author", "", object.ID{}, pStatus, nil, bStatus, err)
	}
	committer, err := resolveActorIdentity(ctx, req.Committer, IdentityCommitter, req.IdentityResolver, req.Clock)
	if err != nil {
		return PreparedCommit{}, wrapCommitOpErr(PhaseIdentity, "Committer", "", object.ID{}, pStatus, nil, bStatus, err)
	}

	parentIDs := make([]object.ID, len(parents))
	for i, p := range parents {
		parentIDs[i] = p.ID()
	}
	hctx := HookContext{
		Tree:           req.Tree.ID(),
		Parents:        parentIDs,
		Author:         author,
		Committer:      committer,
		ContextKind:    effContext,
		Provenance:     provenance,
		SourceCommitID: srcCommitID,
	}

	var reports []HookReport

	// 1. pre-commit hook (skipped by NoVerify or SkipPreCommit).
	if req.Hooks.PreCommit != nil {
		if req.NoVerify || req.Hooks.SkipPreCommit {
			reports = append(reports, HookReport{Role: HookPreCommit, Skipped: true})
		} else {
			if pErr := checkExternalHookPermission(ctx, req.ProgramPermission, req.Hooks.PreCommit, HookPreCommit); pErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhasePreCommitHook, "PreCommit", HookPreCommit, object.ID{}, pStatus, nil, bStatus, pErr)
			}
			out, hErr := req.Hooks.PreCommit.RunPreCommit(ctx, hctx)
			if hErr != nil {
				if errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded) {
					return PreparedCommit{}, wrapCommitOpErr(PhasePreCommitHook, "PreCommit", HookPreCommit, object.ID{}, pStatus, nil, bStatus, hErr)
				}
				refused := &HookRefusedError{Role: HookPreCommit, Output: bytes.Clone(out), Cause: hErr}
				return PreparedCommit{}, wrapCommitOpErr(PhasePreCommitHook, "PreCommit", HookPreCommit, object.ID{}, pStatus, nil, bStatus, refused)
			}
			reports = append(reports, HookReport{Role: HookPreCommit, Ran: true, Output: bytes.Clone(out)})
		}
	} else if req.Hooks.SkipPreCommit {
		reports = append(reports, HookReport{Role: HookPreCommit, Skipped: true})
	}

	// 2. Initial message assembly, preliminary cleanup, and signoff before prepare-commit-msg.
	if err := ctx.Err(); err != nil {
		return PreparedCommit{}, wrapCommitOpErr(PhaseCleanup, "context", "", object.ID{}, pStatus, nil, bStatus, err)
	}
	effComment := req.CommentPrefix
	if req.Cleanup == nil && req.CleanupMode != CleanupVerbatim && provenance != ProvenanceTemplate && len(msgBytes) > 0 {
		msgBytes = stripspaceBytes(msgBytes, "", false)
	}
	if req.Signoff {
		msgBytes = AppendSignoff(msgBytes, committer, effComment)
	}

	// 3. prepare-commit-msg hook (retained under NoVerify!).
	if req.Hooks.PrepareCommitMsg != nil {
		if req.Hooks.SkipPrepareCommitMsg {
			reports = append(reports, HookReport{Role: HookPrepareCommitMsg, Skipped: true})
		} else {
			if pErr := checkExternalHookPermission(ctx, req.ProgramPermission, req.Hooks.PrepareCommitMsg, HookPrepareCommitMsg); pErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhasePrepareCommitMsgHook, "PrepareCommitMsg", HookPrepareCommitMsg, object.ID{}, pStatus, nil, bStatus, pErr)
			}
			repl, out, hErr := req.Hooks.PrepareCommitMsg.RunPrepareCommitMsg(ctx, hctx, bytes.Clone(msgBytes))
			if hErr != nil {
				if errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded) {
					return PreparedCommit{}, wrapCommitOpErr(PhasePrepareCommitMsgHook, "PrepareCommitMsg", HookPrepareCommitMsg, object.ID{}, pStatus, nil, bStatus, hErr)
				}
				refused := &HookRefusedError{Role: HookPrepareCommitMsg, Output: bytes.Clone(out), Cause: hErr}
				return PreparedCommit{}, wrapCommitOpErr(PhasePrepareCommitMsgHook, "PrepareCommitMsg", HookPrepareCommitMsg, object.ID{}, pStatus, nil, bStatus, refused)
			}
			if repl != nil {
				msgBytes = bytes.Clone(repl)
			}
			reports = append(reports, HookReport{Role: HookPrepareCommitMsg, Ran: true, Output: bytes.Clone(out)})
		}
	} else if req.Hooks.SkipPrepareCommitMsg {
		reports = append(reports, HookReport{Role: HookPrepareCommitMsg, Skipped: true})
	}

	// 4. commit-msg hook (skipped by NoVerify or SkipCommitMsg).
	if req.Hooks.CommitMsg != nil {
		if req.NoVerify || req.Hooks.SkipCommitMsg {
			reports = append(reports, HookReport{Role: HookCommitMsg, Skipped: true})
		} else {
			if pErr := checkExternalHookPermission(ctx, req.ProgramPermission, req.Hooks.CommitMsg, HookCommitMsg); pErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhaseCommitMsgHook, "CommitMsg", HookCommitMsg, object.ID{}, pStatus, nil, bStatus, pErr)
			}
			repl, out, hErr := req.Hooks.CommitMsg.RunCommitMsg(ctx, hctx, bytes.Clone(msgBytes))
			if hErr != nil {
				if errors.Is(hErr, context.Canceled) || errors.Is(hErr, context.DeadlineExceeded) {
					return PreparedCommit{}, wrapCommitOpErr(PhaseCommitMsgHook, "CommitMsg", HookCommitMsg, object.ID{}, pStatus, nil, bStatus, hErr)
				}
				refused := &HookRefusedError{Role: HookCommitMsg, Output: bytes.Clone(out), Cause: hErr}
				return PreparedCommit{}, wrapCommitOpErr(PhaseCommitMsgHook, "CommitMsg", HookCommitMsg, object.ID{}, pStatus, nil, bStatus, refused)
			}
			if repl != nil {
				msgBytes = bytes.Clone(repl)
			}
			reports = append(reports, HookReport{Role: HookCommitMsg, Ran: true, Output: bytes.Clone(out)})
		}
	} else if req.Hooks.SkipCommitMsg {
		reports = append(reports, HookReport{Role: HookCommitMsg, Skipped: true})
	}

	// 5. Final message cleanup.
	if err := ctx.Err(); err != nil {
		return PreparedCommit{}, wrapCommitOpErr(PhaseCleanup, "context", "", object.ID{}, pStatus, nil, bStatus, err)
	}
	if req.Cleanup != nil {
		msgBytes, err = req.Cleanup.CleanMessage(ctx, msgBytes, req.CleanupMode, effComment)
		if err != nil {
			if !errors.Is(err, context.Canceled) &&
				!errors.Is(err, context.DeadlineExceeded) &&
				!errors.Is(err, ErrMessageFuncFailed) &&
				!errors.Is(err, ErrInvalidCommitOptions) {
				err = &MessageFuncFailedError{Role: "cleanup", Cause: err}
			}
			return PreparedCommit{}, wrapCommitOpErr(PhaseCleanup, "Cleanup", "", object.ID{}, pStatus, nil, bStatus, err)
		}
	} else {
		msgBytes, err = CleanMessageBytes(msgBytes, req.CleanupMode, effComment)
		if err != nil {
			return PreparedCommit{}, wrapCommitOpErr(PhaseCleanup, "CleanupMode", "", object.ID{}, pStatus, nil, bStatus, err)
		}
	}

	// 6. Empty-message, amend!-body, and empty-commit checks.
	if !req.AllowEmptyMessage && IsMessageEmpty(msgBytes, req.CleanupMode) {
		return PreparedCommit{}, wrapCommitOpErr(
			PhaseCheckEmpty,
			"Message",
			"",
			object.ID{},
			pStatus,
			nil,
			bStatus,
			&EmptyMessageRefusedError{
				MessageKind: EmptyMessage,
				Reason:      "commit message is empty after cleanup",
			},
		)
	}
	if err := CheckAmendBody(msgBytes, req.CleanupMode, req.FixupMessage, req.AllowEmptyMessage); err != nil {
		return PreparedCommit{}, wrapCommitOpErr(PhaseCheckEmpty, "Message", "", object.ID{}, pStatus, nil, bStatus, err)
	}

	if !req.AllowEmpty && effContext != CommitContextMerge && len(parents) <= 1 {
		if len(parents) == 0 {
			emptyT, tErr := object.NewTree(ctx, format, nil)
			if tErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhaseCheckEmpty, "Tree", "", object.ID{}, pStatus, nil, bStatus, tErr)
			}
			if req.Tree.ID() == emptyT.ID() {
				return PreparedCommit{}, wrapCommitOpErr(
					PhaseCheckEmpty,
					"Tree",
					"",
					object.ID{},
					pStatus,
					nil,
					bStatus,
					&EmptyCommitRefusedError{TreeID: req.Tree.ID()},
				)
			}
		} else {
			soleParent := bindRealCommitIfUnbound(parents[0], objs)
			pTree, tErr := soleParent.Tree(ctx)
			if tErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhaseCheckEmpty, "Parents[0].Tree", "", object.ID{}, pStatus, nil, bStatus, object.AttachSourceErrorID(soleParent.ID(), tErr))
			}
			if pTree.ID() == req.Tree.ID() {
				return PreparedCommit{}, wrapCommitOpErr(
					PhaseCheckEmpty,
					"Tree",
					"",
					object.ID{},
					pStatus,
					nil,
					bStatus,
					&EmptyCommitRefusedError{TreeID: req.Tree.ID(), ParentID: soleParent.ID()},
				)
			}
		}
	}

	// 7. Build unsigned commit object (with UTF-8 encoding omission & optional like-git UTF-8 repair).
	encOpt := opt.FromCond(req.Encoding, !IsUTF8CommitEncoding(req.Encoding))
	boundTree := req.Tree
	if object.BoundReader(boundTree) == nil && objs != nil {
		boundTree = object.BindReader(boundTree, objs).(object.Tree)
	}
	boundParents := make([]object.Commit, len(parents))
	for i, p := range parents {
		boundParents[i] = bindRealCommitIfUnbound(p, objs)
	}

	built, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:         boundTree,
		Parents:      boundParents,
		Author:       author,
		Committer:    committer,
		Encoding:     encOpt,
		ExtraHeaders: extraHeaders,
		Message:      object.NewBytesContent(msgBytes),
	})
	if err != nil {
		return PreparedCommit{}, wrapCommitOpErr(PhaseBuild, "CommitSpec", "", object.ID{}, pStatus, nil, bStatus, err)
	}

	var repairNotice *EncodingRepairNotice
	if req.RepairUTF8 && IsUTF8CommitEncoding(req.Encoding) {
		rawUnsigned, rErr := object.ReadAll(ctx, built)
		if rErr != nil {
			return PreparedCommit{}, wrapCommitOpErr(PhaseBuild, "UTF8Repair", "", built.ID(), pStatus, nil, bStatus, rErr)
		}
		repaired, changed := RepairUTF8Bytes(rawUnsigned)
		if changed {
			wrapped, wErr := signature.WrapSignedCommit(ctx, format, built, string(repaired))
			if wErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhaseBuild, "UTF8Repair", "", built.ID(), pStatus, nil, bStatus, wErr)
			}
			built = wrapped
			// Extract repaired message body after header "\n\n".
			finalMsg := msgBytes
			if idx := bytes.Index(repaired, []byte("\n\n")); idx >= 0 {
				finalMsg = bytes.Clone(repaired[idx+2:])
			}
			repairNotice = &EncodingRepairNotice{
				OriginalMessage: bytes.Clone(msgBytes),
				RepairedPayload: bytes.Clone(repaired),
			}
			msgBytes = finalMsg
		}
	}

	// 8. Optional signing (single-format or dual-format when translation is active).
	signed := false
	var dualCompatID object.ID
	if req.Signer != nil {
		tr := discoverTranslatingReader(objs, persisterForTranslate)
		if tr != nil {
			trSig, sErr := tr.SignCommit(ctx, built, req.Signer, req.SignatureFormats...)
			if sErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhaseSign, "Signer", "", built.ID(), pStatus, nil, bStatus, sErr)
			}
			built = trSig.NativeCommit
			dualCompatID = trSig.CompatID
		} else {
			sc, sErr := signature.SignCommit(ctx, built, req.Signer, req.SignatureFormats...)
			if sErr != nil {
				return PreparedCommit{}, wrapCommitOpErr(PhaseSign, "Signer", "", built.ID(), pStatus, nil, bStatus, sErr)
			}
			built = sc
		}
		signed = true
	}

	if objs != nil {
		built = object.BindReader(built, objs).(object.Commit)
	}
	emitCommitEvent(req.Events, PhaseBuild, "prepared commit", built.ID())

	return PreparedCommit{
		Commit:           built,
		Author:           author,
		Committer:        committer,
		FinalMessage:     bytes.Clone(msgBytes),
		Context:          effContext,
		Provenance:       provenance,
		SourceCommitID:   srcCommitID,
		HookReports:      reports,
		EncodingRepair:   repairNotice,
		Signed:           signed,
		DualSignedCompat: dualCompatID,
	}, nil
}

func discoverTranslatingReader(objs object.Reader, persister object.Persister) *translate.TranslatingReader {
	if tr, ok := translate.ReaderOf(persister); ok && tr != nil {
		return tr
	}
	if tr, ok := translate.ReaderOf(objs); ok && tr != nil {
		return tr
	}
	return nil
}

func persistObjectSubgraph(
	ctx context.Context,
	objs object.Reader,
	persister object.Persister,
	root object.Object,
) ([]PersistedObject, []translate.Pair, error) {
	var checker object.Checker
	if c, ok := object.UnwrapAs[object.Checker](persister); ok {
		checker = c
	} else if c, ok := object.UnwrapAs[object.Checker](objs); ok {
		checker = c
	}

	var records []PersistedObject
	seen := make(map[object.ID]bool)
	if checker != nil {
		err := object.WalkObjectGraph(
			ctx,
			checker,
			func(u object.Object) error {
				if !seen[u.ID()] {
					seen[u.ID()] = true
					records = append(records, PersistedObject{
						ID:          u.ID(),
						Kind:        u.Kind(),
						AlreadyHeld: false,
					})
				}
				return nil
			},
			func(h object.Object, alreadyHeld bool) error {
				if !seen[h.ID()] {
					seen[h.ID()] = true
					records = append(records, PersistedObject{
						ID:          h.ID(),
						Kind:        h.Kind(),
						AlreadyHeld: alreadyHeld,
					})
				}
				return nil
			},
			root,
		)
		if err != nil {
			return nil, nil, err
		}
	} else {
		records = []PersistedObject{{ID: root.ID(), Kind: root.Kind(), AlreadyHeld: false}}
	}

	if err := persister.Persist(ctx, root); err != nil {
		return nil, nil, err
	}

	var pairs []translate.Pair
	if tr := discoverTranslatingReader(objs, persister); tr != nil {
		compatFmt := tr.CompatFormat()
		for _, rec := range records {
			cID, mErr := tr.MapID(ctx, rec.ID, compatFmt)
			if mErr == nil && cID.IsSet() {
				pairs = append(pairs, translate.Pair{
					StorageID: rec.ID,
					CompatID:  cID,
				})
			}
		}
	}
	return records, pairs, nil
}

// PrepareAndPersistCommit prepares a commit and persists its object subgraph to
// persister without applying any reference update.
func PrepareAndPersistCommit(
	ctx context.Context,
	objs object.Reader,
	persister object.Persister,
	req PrepareCommitRequest,
) (StagedCommitResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PrepareAndPersistCommit is misuse")
	}
	if persister == nil {
		return StagedCommitResult{}, wrapCommitOpErr(
			PhaseValidate,
			"Persister",
			"",
			object.ID{},
			PersistenceNotReached,
			nil,
			BatchNotSelected,
			&InvalidCommitOptionsError{Option: "Persister", Reason: "persister must not be nil"},
		)
	}
	if f, ok := object.UnwrapAs[object.Formatter](persister); ok && f.Format().Valid() {
		if req.Format == object.FormatUnset {
			req.Format = f.Format()
		} else if req.Format != f.Format() {
			return StagedCommitResult{}, wrapCommitOpErr(
				PhaseValidate,
				"Format",
				"",
				object.ID{},
				PersistenceNotReached,
				nil,
				BatchNotSelected,
				&object.FormatMismatchError{Expected: f.Format(), Actual: req.Format},
			)
		}
	}

	prep, err := prepareCommitInternal(ctx, objs, persister, req, PersistenceNotReached, BatchNotSelected)
	if err != nil {
		return StagedCommitResult{}, err
	}

	persisted, pairs, err := persistObjectSubgraph(ctx, objs, persister, prep.Commit)
	if err != nil {
		return StagedCommitResult{}, wrapCommitOpErr(
			PhasePersist,
			"Persister",
			"",
			prep.ID(),
			PersistenceFailed,
			nil,
			BatchNotSelected,
			err,
		)
	}
	emitCommitEvent(req.Events, PhasePersist, "persisted commit", prep.ID())

	return StagedCommitResult{
		Prepared:         prep,
		Persisted:        persisted,
		TranslationPairs: pairs,
	}, nil
}

func rawStoreDirectTargetUnchanged(
	ctx context.Context,
	refUpdater reference.Updater,
	name reference.Name,
	noDeref bool,
	targetID object.ID,
) bool {
	if _, isPolicyManaged := reference.UnwrapAs[reflog.HistoryPolicyReporter](refUpdater); isPolicyManaged {
		return false
	}
	r, ok := reference.UnwrapAs[reference.Reader](refUpdater)
	if !ok {
		return false
	}
	if noDeref {
		val, err := r.Lookup(ctx, name)
		return err == nil && val.IsDirect() && val.TargetID() == targetID
	}
	res, err := reference.ResolveWithOptions(ctx, r, name, reference.ResolveOptions{MaxSymrefDepth: 64})
	return err == nil && !res.Unborn && res.ID == targetID
}

// CreateCommit prepares a commit, persists its object subgraph, updates req.Ref
// in a single reference/reflog batch (preserving checked-out-branch protection
// unless the caller explicitly attaches an override to ctx), and runs
// post-publication hooks.
func CreateCommit(
	ctx context.Context,
	objs object.Reader,
	persister object.Persister,
	refUpdater reference.Updater,
	req CreateCommitRequest,
) (CommitResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in CreateCommit is misuse")
	}

	// 1. Validate writable capabilities, format agreement, reference syntax, and
	// expectation BEFORE checking ctx.Err.
	if persister == nil {
		return CommitResult{}, wrapCommitOpErr(
			PhaseValidate,
			"Persister",
			"",
			object.ID{},
			PersistenceNotReached,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{Option: "Persister", Reason: "persister must not be nil"},
		)
	}
	if refUpdater == nil {
		return CommitResult{}, wrapCommitOpErr(
			PhaseValidate,
			"RefUpdater",
			"",
			object.ID{},
			PersistenceNotReached,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{Option: "RefUpdater", Reason: "reference updater must not be nil"},
		)
	}

	var expectedFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](persister); ok && f.Format().Valid() {
		expectedFmt = f.Format()
	}
	if rf, ok := reference.UnwrapAs[object.Formatter](refUpdater); ok && rf.Format().Valid() {
		if !expectedFmt.Valid() {
			expectedFmt = rf.Format()
		} else if rf.Format() != expectedFmt {
			return CommitResult{}, wrapCommitOpErr(
				PhaseValidate,
				"RefUpdater",
				"",
				object.ID{},
				PersistenceNotReached,
				nil,
				BatchNotReached,
				&object.FormatMismatchError{Expected: expectedFmt, Actual: rf.Format()},
			)
		}
	}
	if expectedFmt.Valid() && req.Prepare.Format == object.FormatUnset {
		req.Prepare.Format = expectedFmt
	}

	if err := validatePrepareRequestUpfront(objs, req.Prepare, &expectedFmt); err != nil {
		return CommitResult{}, wrapCommitOpErr(PhaseValidate, "Prepare", "", object.ID{}, PersistenceNotReached, nil, BatchNotReached, err)
	}

	if req.Ref.IsZero() {
		return CommitResult{}, wrapCommitOpErr(
			PhaseValidate,
			"Ref",
			"",
			object.ID{},
			PersistenceNotReached,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{Option: "Ref", Reason: "target reference name must not be empty"},
		)
	}
	if _, err := reference.NewName(req.Ref.String()); err != nil {
		return CommitResult{}, wrapCommitOpErr(PhaseValidate, "Ref", "", object.ID{}, PersistenceNotReached, nil, BatchNotReached, err)
	}

	if !req.HistoryMode.Valid() {
		return CommitResult{}, wrapCommitOpErr(
			PhaseValidate,
			"HistoryMode",
			"",
			object.ID{},
			PersistenceNotReached,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{
				Option: "HistoryMode",
				Value:  req.HistoryMode.String(),
				Reason: "unknown commit history mode",
			},
		)
	}

	var effExpect reference.Expectation
	if req.Prepare.AmendCommit != nil {
		amendExp := reference.ExpectID(req.Prepare.AmendCommit.ID())
		if req.Expectation != nil && (req.Expectation.Kind() != reference.ExpectDirect || req.Expectation.ID() != amendExp.ID()) {
			return CommitResult{}, wrapCommitOpErr(
				PhaseValidate,
				"Expectation",
				"",
				object.ID{},
				PersistenceNotReached,
				nil,
				BatchNotReached,
				&InvalidCommitOptionsError{
					Option: "Expectation",
					Value:  req.Expectation.String(),
					Reason: "amend expectation must match AmendCommit ID",
				},
			)
		}
		effExpect = amendExp
	} else if req.Expectation == nil {
		return CommitResult{}, wrapCommitOpErr(
			PhaseValidate,
			"Expectation",
			"",
			object.ID{},
			PersistenceNotReached,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{
				Option: "Expectation",
				Reason: "commit creation requires an explicit reference expectation",
			},
		)
	} else {
		effExpect = *req.Expectation
	}
	if effExpect.Kind() == reference.ExpectDirect && effExpect.ID().IsSet() && effExpect.ID().Format() != expectedFmt {
		return CommitResult{}, wrapCommitOpErr(
			PhaseValidate,
			"Expectation",
			"",
			object.ID{},
			PersistenceNotReached,
			nil,
			BatchNotReached,
			&object.FormatMismatchError{Expected: expectedFmt, Actual: effExpect.ID().Format(), ID: effExpect.ID()},
		)
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Ref, effExpect, nil); err != nil {
		return CommitResult{}, wrapCommitOpErr(PhaseValidate, "Expectation", "", object.ID{}, PersistenceNotReached, nil, BatchNotReached, err)
	}

	if err := ctx.Err(); err != nil {
		return CommitResult{}, wrapCommitOpErr(PhaseValidate, "context", "", object.ID{}, PersistenceNotReached, nil, BatchNotReached, err)
	}

	// 2. Check post-publication external program permissions BEFORE persisting.
	if req.Prepare.Hooks.PostCommit != nil && !req.Prepare.Hooks.SkipPostCommit {
		if pErr := checkExternalHookPermission(ctx, req.Prepare.ProgramPermission, req.Prepare.Hooks.PostCommit, HookPostCommit); pErr != nil {
			return CommitResult{}, wrapCommitOpErr(PhasePermission, "PostCommit", HookPostCommit, object.ID{}, PersistenceNotReached, nil, BatchNotReached, pErr)
		}
	}
	isAmend := req.Prepare.AmendCommit != nil || req.Prepare.Context == CommitContextAmend
	if isAmend && req.Prepare.Hooks.PostRewrite != nil && !req.Prepare.Hooks.SkipPostRewrite {
		if pErr := checkExternalHookPermission(ctx, req.Prepare.ProgramPermission, req.Prepare.Hooks.PostRewrite, HookPostRewrite); pErr != nil {
			return CommitResult{}, wrapCommitOpErr(PhasePermission, "PostRewrite", HookPostRewrite, object.ID{}, PersistenceNotReached, nil, BatchNotReached, pErr)
		}
	}

	// 3. Prepare in-memory commit.
	prep, err := prepareCommitInternal(ctx, objs, persister, req.Prepare, PersistenceNotReached, BatchNotReached)
	if err != nil {
		return CommitResult{}, err
	}

	// Resolve reflog history identity and message before persistence if required by
	// HistoryMode, WithRecordHistory, or store HistoryPolicy.
	var logInput opt.Val[reflog.Input]
	batchCtx := ctx
	explicitLog := false
	switch req.HistoryMode {
	case reflog.HistoryAlways:
		explicitLog = true
	case reflog.HistoryIfExists:
		if lc, ok := reference.UnwrapAs[reflog.Checker](refUpdater); ok {
			targetForCheck := req.Ref
			if !req.NoDeref {
				if r, hasR := reference.UnwrapAs[reference.Reader](refUpdater); hasR {
					res, rErr := reference.ResolveWithOptions(ctx, r, req.Ref, reference.ResolveOptions{MaxSymrefDepth: 64})
					if rErr != nil {
						if !errors.Is(rErr, reference.ErrNotExist) {
							return CommitResult{}, wrapCommitOpErr(PhaseReferenceBatch, "HistoryMode", "", prep.ID(), PersistenceNotReached, nil, BatchNotReached, rErr)
						}
						targetForCheck = req.Ref
					} else if !res.Name.IsZero() {
						targetForCheck = res.Name
					}
				}
			}
			exists, hErr := lc.HasHistory(ctx, targetForCheck)
			if hErr != nil {
				return CommitResult{}, wrapCommitOpErr(PhaseReferenceBatch, "HistoryMode", "", prep.ID(), PersistenceNotReached, nil, BatchNotReached, hErr)
			}
			explicitLog = exists
		}
	}
	_, hasStorePolicy := reflog.HistoryPolicyOf(refUpdater)
	if explicitLog || reflog.RecordHistoryFromContext(ctx) || hasStorePolicy {
		var histIdent object.Identity
		if req.HistoryActor != nil {
			histIdent, err = resolveActorIdentity(ctx, req.HistoryActor, IdentityReflog, req.Prepare.IdentityResolver, req.Prepare.Clock)
			if err != nil {
				return CommitResult{}, wrapCommitOpErr(PhaseIdentity, "HistoryActor", "", prep.ID(), PersistenceNotReached, nil, BatchNotReached, err)
			}
		} else {
			histIdent = prep.Committer
		}
		msgForHistory := prep.FinalMessage
		if prep.EncodingRepair != nil {
			msgForHistory = prep.EncodingRepair.OriginalMessage
		}
		histMsg := FormatCommitHistoryMessage(
			prep.Context,
			msgForHistory,
			req.ReflogActionOverride,
			req.ExplicitHistoryMessage,
		)
		if explicitLog {
			if !rawStoreDirectTargetUnchanged(ctx, refUpdater, req.Ref, req.NoDeref, prep.ID()) {
				logInput = opt.Of(reflog.Input{
					Committer: histIdent,
					Message:   histMsg,
				})
			}
		} else {
			batchCtx = reflog.WithLogMetadata(ctx, histIdent, histMsg)
		}
	}

	// 4. Persist commit subgraph.
	if err := ctx.Err(); err != nil {
		return CommitResult{}, wrapCommitOpErr(PhasePersist, "context", "", prep.ID(), PersistenceNotReached, nil, BatchNotReached, err)
	}
	persisted, pairs, err := persistObjectSubgraph(ctx, objs, persister, prep.Commit)
	if err != nil {
		return CommitResult{}, wrapCommitOpErr(PhasePersist, "Persister", "", prep.ID(), PersistenceFailed, nil, BatchNotReached, err)
	}
	emitCommitEvent(req.Prepare.Events, PhasePersist, "persisted commit", prep.ID())

	// 5. Reference and reflog batch.
	if err := ctx.Err(); err != nil {
		return CommitResult{}, wrapCommitOpErr(PhaseReferenceBatch, "context", "", prep.ID(), PersistenceCompleted, persisted, BatchNotReached, err)
	}
	upd := reflog.BatchUpdate{
		Name:    req.Ref,
		Old:     effExpect,
		New:     reference.SetDirect(prep.ID()),
		NoDeref: req.NoDeref,
		Log:     logInput,
	}
	batchRes, err := reflog.Update(batchCtx, refUpdater, reflog.Batch{
		Updates: []reflog.BatchUpdate{upd},
	})
	if err != nil {
		return CommitResult{}, wrapCommitOpErr(PhaseReferenceBatch, req.Ref.String(), "", prep.ID(), PersistenceCompleted, persisted, BatchFailed, err)
	}
	emitCommitEvent(req.Prepare.Events, PhaseReferenceBatch, "updated reference "+req.Ref.String(), prep.ID())

	// 6. Post-publication hooks (failures reported beside success).
	var postReports []HookReport
	parentIDs := make([]object.ID, 0)
	if ps, pErr := prep.Commit.Parents(ctx); pErr == nil {
		for _, p := range ps {
			parentIDs = append(parentIDs, p.ID())
		}
	}
	hctx := HookContext{
		Tree:           req.Prepare.Tree.ID(),
		Parents:        parentIDs,
		Author:         prep.Author,
		Committer:      prep.Committer,
		ContextKind:    prep.Context,
		Provenance:     prep.Provenance,
		SourceCommitID: prep.SourceCommitID,
	}

	if req.Prepare.Hooks.PostCommit != nil {
		if req.Prepare.Hooks.SkipPostCommit {
			postReports = append(postReports, HookReport{Role: HookPostCommit, Skipped: true})
		} else {
			out, hErr := req.Prepare.Hooks.PostCommit.RunPostCommit(ctx, hctx, prep.ID())
			postReports = append(postReports, HookReport{
				Role:   HookPostCommit,
				Ran:    true,
				Output: bytes.Clone(out),
				Err:    hErr,
			})
		}
	} else if req.Prepare.Hooks.SkipPostCommit {
		postReports = append(postReports, HookReport{Role: HookPostCommit, Skipped: true})
	}

	if prep.Context == CommitContextAmend && req.Prepare.AmendCommit != nil && req.Prepare.Hooks.PostRewrite != nil {
		if req.Prepare.Hooks.SkipPostRewrite {
			postReports = append(postReports, HookReport{Role: HookPostRewrite, Skipped: true})
		} else {
			out, hErr := req.Prepare.Hooks.PostRewrite.RunPostRewrite(ctx, "amend", []RewritePair{{
				OldID: req.Prepare.AmendCommit.ID(),
				NewID: prep.ID(),
			}})
			postReports = append(postReports, HookReport{
				Role:   HookPostRewrite,
				Ran:    true,
				Output: bytes.Clone(out),
				Err:    hErr,
			})
		}
	} else if prep.Context == CommitContextAmend && req.Prepare.Hooks.SkipPostRewrite {
		postReports = append(postReports, HookReport{Role: HookPostRewrite, Skipped: true})
	}

	return CommitResult{
		Prepared:         prep,
		Persisted:        persisted,
		TranslationPairs: pairs,
		BatchResult:      batchRes,
		PostHookReports:  postReports,
	}, nil
}
