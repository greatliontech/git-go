// Package submodule implements multi-repository Git submodule workflows,
// including listing, status and summary inspection, registration, update,
// URL and branch synchronization, absorption, movement, removal, and
// module-directory migration. Core operations run through an explicit [Target]
// and narrow capability seams ([Resolver], [Cloner], [ConfigStore], and
// [CommandRunner]) without reading ambient configuration or assuming a
// fixed .git filesystem layout.
//
// # Start Here
//
//   - [ForWorktree], [ForRepository], [ForIndex], [ForTree], and [ForStores]:
//     build a [Target] for inspection or mutation, and use
//     [NewDirectoryResolver] and [NewTransportCloner] for standard on-disk
//     submodule resolution and cloning.
//   - [List], [Status], [Summary], and [NewWorktreeStatusHandler]: inspect
//     declared submodules, checkout mismatches, and commit summaries.
//   - [Add], [Init], [Deinit], [Update], and [Sync]: register, initialize,
//     update, and synchronize submodule checkouts and URLs.
//   - [SetURL], [SetBranch], [Move], [Remove], [Absorb], and [MigrateGitDirs]:
//     update submodule metadata, relocate or remove submodules, and absorb or
//     migrate embedded git directories.
package submodule

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/rules/attr"
	rulesub "github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

// CommitRelation classifies the relation between a parent's submodule pointer
// and the submodule's worktree.
type CommitRelation uint8

const (
	// RelationConflicted indicates the parent's index holds the path at a
	// non-zero conflict stage (1..3).
	RelationConflicted CommitRelation = iota + 1
	// RelationUninitialized indicates the submodule is inactive or no
	// recognized repository exists at its path.
	RelationUninitialized
	// RelationRecordedMatch indicates the submodule worktree's HEAD resolves to
	// the parent pointer's commit ID.
	RelationRecordedMatch
	// RelationCheckoutMismatch indicates the submodule worktree is populated
	// and active, and its HEAD resolves to another commit (or is unborn).
	RelationCheckoutMismatch
)

// Valid reports whether r is a defined non-zero [CommitRelation].
func (r CommitRelation) Valid() bool {
	return r >= RelationConflicted && r <= RelationCheckoutMismatch
}

// String returns the canonical hyphenated name of r, or "unset" for zero.
func (r CommitRelation) String() string {
	switch r {
	case 0:
		return "unset"
	case RelationConflicted:
		return "conflicted"
	case RelationUninitialized:
		return "uninitialized"
	case RelationRecordedMatch:
		return "recorded-match"
	case RelationCheckoutMismatch:
		return "checkout-mismatch"
	default:
		return fmt.Sprintf("commit-relation(%d)", uint8(r))
	}
}

// ChangeFlags records working-tree dirtiness facts alongside [CommitRelation]
// after applying effective `ignore` suppression.
type ChangeFlags struct {
	ModifiedContent  bool
	UntrackedContent bool
}

// DeclarationSource selects where `.gitmodules` declarations are read from.
type DeclarationSource uint8

const (
	// SourceAuto reads `.gitmodules` from the live parent Workspace when
	// available, falling back to the parent Index and then the parent Tree.
	SourceAuto DeclarationSource = iota
	// SourceWorkspace reads `.gitmodules` from the parent Workspace.
	SourceWorkspace
	// SourceIndex reads stage-0 `.gitmodules` from the parent Index.
	SourceIndex
	// SourceTree reads `.gitmodules` from the parent Tree (or HEAD commit tree).
	SourceTree
)

// Valid reports whether s is a defined [DeclarationSource].
func (s DeclarationSource) Valid() bool {
	return s <= SourceTree
}

// String returns the canonical name of s.
func (s DeclarationSource) String() string {
	switch s {
	case SourceAuto:
		return "auto"
	case SourceWorkspace:
		return "workspace"
	case SourceIndex:
		return "index"
	case SourceTree:
		return "tree"
	default:
		return fmt.Sprintf("declaration-source(%d)", uint8(s))
	}
}

// ConfigReader abstracts read-only parent submodule configuration inspection
// without coupling `porcelain/submodule` to `.gitconfig` INI files.
//
// `*config/stores.SubmoduleConfigStore` satisfies ConfigReader implicitly.
type ConfigReader interface {
	ResolveSubmoduleState(
		ctx context.Context,
		decl rulesub.Declaration,
		subPath string,
		attrs attr.Reader,
	) (rulesub.Choice, error)
	MatchesAddActive(ctx context.Context, subPath string) (configured bool, matched bool, err error)
	ResolveDefaultRemote(ctx context.Context, currentBranch reference.Name) (rulesub.DefaultRemoteInfo, error)
	ReadLayoutFlags(ctx context.Context) (rulesub.LayoutFlags, error)
	LookupGitDir(ctx context.Context, subName string) (rulesub.GitDirMapping, error)
	ListGitDirs(ctx context.Context) (map[string]string, error)
}

// ConfigStore extends [ConfigReader] with atomic durable submodule
// configuration mutations and `extensions.submodulePathConfig` migration.
//
// `*config/stores.SubmoduleConfigStore` satisfies ConfigStore implicitly over
// `<CommonDir>/config` and `<GitDir>/config.worktree`.
type ConfigStore interface {
	ConfigReader
	SetSubmoduleValues(ctx context.Context, patch rulesub.ValuesPatch) error
	RemoveSubmoduleSection(ctx context.Context, subName string, worktreeScope bool, waitBound time.Duration) (bool, error)
	PrecheckSubmodulePathConfigMigration(ctx context.Context) error
	EnableSubmodulePathConfigExtension(ctx context.Context, waitBound time.Duration) error
}

// ChildRemoteConfigStore reads and updates `remote.<name>.url` and
// `branch.<name>.remote` entries in a child submodule repository's local
// configuration.
//
// `*config/stores.SubmoduleConfigStore` satisfies ChildRemoteConfigStore
// implicitly without exposing filesystem directory paths on the interface.
type ChildRemoteConfigStore interface {
	ReadLocalRemotes(ctx context.Context) (remoteURLs map[string][]string, branchRemote map[string]string, err error)
	SetLocalRemoteURL(ctx context.Context, remoteName, newURL string, waitBound time.Duration) error
}

// CommandRunner executes an authorized custom `!<command>` update strategy
// configured in parent configuration.
//
// `*config/repo.SubmoduleCommandRunner` satisfies CommandRunner implicitly.
type CommandRunner interface {
	RunUpdateCommand(
		ctx context.Context,
		subName string,
		subPath string,
		worktreeDir string,
		command string,
		commitHex string,
	) error
}

// CommandRunnerFunc adapts a plain function to [CommandRunner].
type CommandRunnerFunc func(
	ctx context.Context,
	subName string,
	subPath string,
	worktreeDir string,
	command string,
	commitHex string,
) error

// RunUpdateCommand invokes f, failing with [*object.CapabilityUnavailableError]
// when f is nil.
func (f CommandRunnerFunc) RunUpdateCommand(
	ctx context.Context,
	subName string,
	subPath string,
	worktreeDir string,
	command string,
	commitHex string,
) error {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in CommandRunnerFunc.RunUpdateCommand is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f == nil {
		return &object.CapabilityUnavailableError{
			Capability: "submodule.CommandRunner",
			Subject:    subName,
		}
	}
	return f(ctx, subName, subPath, worktreeDir, command, commitHex)
}

// EventKind classifies structured submodule events.
type EventKind uint8

const (
	// EventStepStart signals the start of an ordered submodule step.
	EventStepStart EventKind = iota + 1
	// EventStepDone signals the completion of an ordered submodule step.
	EventStepDone
	// EventNotice carries an informational or diagnostic submodule message.
	EventNotice
)

// Valid reports whether k is a defined non-zero [EventKind].
func (k EventKind) Valid() bool {
	return k >= EventStepStart && k <= EventNotice
}

// String returns the canonical name of k.
func (k EventKind) String() string {
	switch k {
	case EventStepStart:
		return "step-start"
	case EventStepDone:
		return "step-done"
	case EventNotice:
		return "notice"
	default:
		return "unknown"
	}
}

// Event describes one ordered execution step or notice emitted by a submodule
// operation.
type Event struct {
	Kind      EventKind
	Operation string
	Submodule string
	Path      string
	Step      string
	Message   string
}

// EventSink receives structured submodule events in execution order.
type EventSink interface {
	OnEvent(ctx context.Context, event Event)
}

// EventSinkFunc adapts a function to [EventSink].
type EventSinkFunc func(ctx context.Context, event Event)

// OnEvent invokes f(ctx, event) when f is non-nil; panics on nil ctx.
func (f EventSinkFunc) OnEvent(ctx context.Context, event Event) {
	if ctx == nil {
		panic("porcelain/submodule: nil context.Context in EventSinkFunc.OnEvent is misuse")
	}
	if f == nil {
		return
	}
	f(ctx, event)
}

func emitEvent(ctx context.Context, sink EventSink, ev Event) {
	if sink == nil {
		return
	}
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		return
	}
	sink.OnEvent(ctx, ev)
}

// StepStatus classifies the completion state of an ordered multi-step submodule
// operation.
type StepStatus uint8

const (
	// StepApplied indicates the step completed and applied its changes.
	StepApplied StepStatus = iota + 1
	// StepFailed indicates the step failed.
	StepFailed
	// StepUnattempted indicates the step was not attempted.
	StepUnattempted
)

// Valid reports whether s is a defined non-zero [StepStatus].
func (s StepStatus) Valid() bool {
	return s >= StepApplied && s <= StepUnattempted
}

// String returns `"applied"`, `"failed"`, or `"unattempted"`.
func (s StepStatus) String() string {
	switch s {
	case StepApplied:
		return "applied"
	case StepFailed:
		return "failed"
	case StepUnattempted:
		return "unattempted"
	default:
		return fmt.Sprintf("step-status(%d)", uint8(s))
	}
}

// StepRecord records one ordered step within a submodule operation.
type StepRecord struct {
	Submodule string
	Path      string
	Step      string
	Status    StepStatus
	Detail    string
}

type targetMode uint8

const (
	targetInvalid targetMode = iota
	targetWorktree
	targetStores
	targetTree
	targetIndex
)

// Target supplies the single-source-of-truth parent capabilities for submodule
// inspection and lifecycle operations.
//
// Construct a Target with [ForRepository], [ForWorktree], [ForStores],
// [ForTree], or [ForIndex], and attach optional capabilities via `With*` value
// modifiers.
type Target struct {
	mode         targetMode
	hashFmt      object.Format
	wt           *worktree.Worktree
	objs         object.Reader
	refs         reference.Reader
	headRef      reference.Name
	tree         object.Tree
	idx          index.Reader
	cfg          ConfigReader
	resolver     Resolver
	cloner       Cloner
	cmdRunner    CommandRunner
	urlPolicy    urlpolicy.Policy
	schemePolicy transport.SchemePolicy
	events       EventSink
	attrs        attr.Reader
	caseFold     bool
	lockWait     time.Duration
	hasWait      bool
}

func effectiveWorktreeHead(wt *worktree.Worktree) reference.Name {
	if wt != nil && !wt.HeadRef().IsZero() {
		return wt.HeadRef()
	}
	return reference.MustNewName("HEAD")
}

func effectiveChildHeadRef(childRepo *repository.Repository, childWT *worktree.Worktree) reference.Name {
	if childWT != nil && !childWT.HeadRef().IsZero() {
		return childWT.HeadRef()
	}
	if childRepo != nil && !childRepo.ImplicitHead().IsZero() {
		return childRepo.ImplicitHead()
	}
	return reference.MustNewName("HEAD")
}

func inferSubmoduleStoreFormat(objs object.Reader, refs reference.Reader, explicitFmt object.Format) (object.Format, error) {
	if explicitFmt != object.FormatUnset && !explicitFmt.Valid() {
		return 0, &rulesub.LifecycleRefusedError{
			Check:  "target-format",
			Value:  fmt.Sprintf("%v", explicitFmt),
			Detail: "invalid object.Format",
		}
	}
	var fmtOut object.Format
	if fmtObj, ok := object.UnwrapAs[object.Formatter](objs); ok && fmtObj.Format().Valid() {
		fmtOut = fmtObj.Format()
	}
	if fmtRef, ok := reference.UnwrapAs[object.Formatter](refs); ok && fmtRef.Format().Valid() {
		if fmtOut.Valid() && fmtRef.Format() != fmtOut {
			return 0, &repository.InconsistentPartsError{
				Part:           "references",
				ExpectedFormat: fmtOut,
				ActualFormat:   fmtRef.Format(),
				Reason:         "hash format mismatch across object.Reader and reference.Reader",
			}
		}
		if !fmtOut.Valid() {
			fmtOut = fmtRef.Format()
		}
	}
	if explicitFmt.Valid() {
		if fmtOut.Valid() && explicitFmt != fmtOut {
			return 0, &repository.InconsistentPartsError{
				Part:           "format",
				ExpectedFormat: fmtOut,
				ActualFormat:   explicitFmt,
				Reason:         "explicit hash format disagrees with store format",
			}
		}
		fmtOut = explicitFmt
	}
	if !fmtOut.Valid() {
		fmtOut = object.SHA1
	}
	return fmtOut, nil
}

// ForRepository constructs a worktree-free [Target] backed by repo's object and
// reference stores. Submodule gitlinks and `.gitmodules` declarations resolve
// from `HEAD`'s commit tree unless an explicit tree or index is attached via
// [Target.WithTree] or [Target.WithIndex].
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &rulesub.LifecycleRefusedError{
			Check:  "target-repository",
			Detail: "nil *repository.Repository",
		}
	}
	objs := repo.Objects()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "submodule.ForRepository",
		}
	}
	refs := repo.References()
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "submodule.ForRepository",
		}
	}
	format, err := inferSubmoduleStoreFormat(objs, refs, repo.Format())
	if err != nil {
		return Target{}, err
	}
	return Target{
		mode:    targetStores,
		hashFmt: format,
		objs:    objs,
		refs:    refs,
		headRef: repo.ImplicitHead(),
	}, nil
}

// ForStores constructs a worktree-free [Target] from narrow [object.Reader] and
// [reference.Reader] capabilities. Submodule gitlinks and `.gitmodules`
// declarations resolve from `HEAD`'s commit tree unless an explicit tree or
// index is attached via [Target.WithTree] or [Target.WithIndex].
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "submodule.ForStores",
		}
	}
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "submodule.ForStores",
		}
	}
	effFmt, err := inferSubmoduleStoreFormat(objs, refs, format)
	if err != nil {
		return Target{}, err
	}
	return Target{
		mode:    targetStores,
		hashFmt: effFmt,
		objs:    objs,
		refs:    refs,
	}, nil
}

// ForWorktree constructs a [Target] backed by a live parent [*worktree.Worktree].
func ForWorktree(wt *worktree.Worktree) (Target, error) {
	if wt == nil {
		return Target{}, &rulesub.LifecycleRefusedError{
			Check:  "target-worktree",
			Detail: "nil *worktree.Worktree",
		}
	}
	return Target{
		mode:    targetWorktree,
		hashFmt: wt.Format(),
		wt:      wt,
		objs:    wt.Objects(),
		refs:    wt.References(),
		headRef: wt.HeadRef(),
		idx:     wt.IndexStore(),
	}, nil
}

// ForTree constructs a worktree-free [Target] backed by objs, refs, and tree
// for commit/tree submodule inspection and configuration registration.
func ForTree(objs object.Reader, refs reference.Reader, tree object.Tree) (Target, error) {
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "submodule.ForTree",
		}
	}
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "submodule.ForTree",
		}
	}
	if tree == nil {
		return Target{}, &rulesub.LifecycleRefusedError{
			Check:  "target-tree",
			Detail: "nil object.Tree",
		}
	}
	format := tree.Format()
	if !format.Valid() {
		return Target{}, &rulesub.LifecycleRefusedError{
			Check:  "target-tree",
			Detail: "object.Tree has unset hash format",
		}
	}
	if fmtObj, ok := object.UnwrapAs[object.Formatter](objs); ok && fmtObj.Format() != format {
		return Target{}, &repository.InconsistentPartsError{
			Part:           "tree",
			ExpectedFormat: fmtObj.Format(),
			ActualFormat:   format,
			Reason:         "hash format mismatch across object.Reader and object.Tree",
		}
	}
	if fmtRef, ok := reference.UnwrapAs[object.Formatter](refs); ok && fmtRef.Format() != format {
		return Target{}, &repository.InconsistentPartsError{
			Part:           "tree",
			ExpectedFormat: fmtRef.Format(),
			ActualFormat:   format,
			Reason:         "hash format mismatch across reference.Reader and object.Tree",
		}
	}
	return Target{
		mode:    targetTree,
		hashFmt: format,
		objs:    objs,
		refs:    refs,
		tree:    tree,
	}, nil
}

// ForIndex constructs a worktree-free [Target] backed by objs, refs, and idx
// for cached index submodule inspection and configuration registration.
func ForIndex(objs object.Reader, refs reference.Reader, idx index.Reader) (Target, error) {
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "submodule.ForIndex",
		}
	}
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "submodule.ForIndex",
		}
	}
	if idx == nil {
		return Target{}, &rulesub.LifecycleRefusedError{
			Check:  "target-index",
			Detail: "nil index.Reader",
		}
	}
	format := idx.Format()
	if !format.Valid() {
		return Target{}, &rulesub.LifecycleRefusedError{
			Check:  "target-index",
			Detail: "index.Reader has unset hash format",
		}
	}
	if fmtObj, ok := object.UnwrapAs[object.Formatter](objs); ok && fmtObj.Format() != format {
		return Target{}, &repository.InconsistentPartsError{
			Part:           "index",
			ExpectedFormat: fmtObj.Format(),
			ActualFormat:   format,
			Reason:         "hash format mismatch across object.Reader and index.Reader",
		}
	}
	if fmtRef, ok := reference.UnwrapAs[object.Formatter](refs); ok && fmtRef.Format() != format {
		return Target{}, &repository.InconsistentPartsError{
			Part:           "index",
			ExpectedFormat: fmtRef.Format(),
			ActualFormat:   format,
			Reason:         "hash format mismatch across reference.Reader and index.Reader",
		}
	}
	return Target{
		mode:    targetIndex,
		hashFmt: format,
		objs:    objs,
		refs:    refs,
		idx:     idx,
	}, nil
}

// WithTree returns a copy of t reading submodule gitlinks and `.gitmodules`
// declarations from tree, detaching any bound [*worktree.Worktree] or
// [index.Reader] so t operates over tree without dual-state ambiguity.
func (t Target) WithTree(tree object.Tree) Target {
	if t.mode == targetInvalid {
		return t
	}
	t.wt = nil
	t.idx = nil
	t.tree = tree
	if tree != nil {
		t.mode = targetTree
	} else {
		t.mode = targetStores
	}
	return t
}

// WithIndex returns a copy of t reading submodule gitlinks and `.gitmodules`
// declarations from idx, detaching any bound [*worktree.Worktree] or
// [object.Tree] so t operates over idx without dual-state ambiguity.
func (t Target) WithIndex(idx index.Reader) Target {
	if t.mode == targetInvalid {
		return t
	}
	t.wt = nil
	t.tree = nil
	t.idx = idx
	if idx != nil {
		t.mode = targetIndex
	} else {
		t.mode = targetStores
	}
	return t
}

// WithConfig attaches a [ConfigReader] (or writable [ConfigStore]) to t.
func (t Target) WithConfig(cfg ConfigReader) Target {
	t.cfg = cfg
	return t
}

// WithResolver attaches a submodule [Resolver] to t.
func (t Target) WithResolver(r Resolver) Target {
	if fn, ok := r.(ResolverFunc); ok && fn == nil {
		t.resolver = nil
		return t
	}
	t.resolver = r
	return t
}

// WithCloner attaches a child-repository [Cloner] to t.
func (t Target) WithCloner(c Cloner) Target {
	if fn, ok := c.(ClonerFunc); ok && fn == nil {
		t.cloner = nil
		return t
	}
	t.cloner = c
	return t
}

// WithCommandRunner attaches a custom-update [CommandRunner] to t.
func (t Target) WithCommandRunner(r CommandRunner) Target {
	if fn, ok := r.(CommandRunnerFunc); ok && fn == nil {
		t.cmdRunner = nil
		return t
	}
	t.cmdRunner = r
	return t
}

// WithURLPolicy attaches a [urlpolicy.Policy] for validating declaration and
// remote URLs before opening or network access.
func (t Target) WithURLPolicy(p urlpolicy.Policy) Target {
	if fn, ok := p.(urlpolicy.PolicyFunc); ok && fn == nil {
		t.urlPolicy = nil
		return t
	}
	t.urlPolicy = p
	return t
}

// WithSchemePolicy attaches a [transport.SchemePolicy] for validating submodule
// remote schemes when [UpdateOptions.Dial] or [TransportClonerOptions.Dial]
// leaves SchemePolicy unset or at [transport.DefaultGitSchemePolicy].
func (t Target) WithSchemePolicy(p transport.SchemePolicy) Target {
	if fn, ok := p.(transport.SchemePolicyFunc); ok && fn == nil {
		t.schemePolicy = nil
		return t
	}
	t.schemePolicy = p
	return t
}

func sameSchemePolicy(a, b transport.SchemePolicy) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	return va.Comparable() && vb.Comparable() && a == b
}

func (t Target) resolveEffectiveURLPolicy(dial transport.DialOptions) urlpolicy.Policy {
	if dial.URLPolicy != nil {
		if fn, ok := dial.URLPolicy.(urlpolicy.PolicyFunc); !ok || fn != nil {
			return dial.URLPolicy
		}
	}
	return t.urlPolicy
}

func (t Target) resolveEffectiveSchemePolicy(dial transport.DialOptions) transport.SchemePolicy {
	if dial.SchemePolicy == nil {
		return t.schemePolicy
	}
	if t.schemePolicy != nil && sameSchemePolicy(dial.SchemePolicy, transport.DefaultGitSchemePolicy()) {
		return t.schemePolicy
	}
	return dial.SchemePolicy
}

// WithEvents attaches an [EventSink] to t.
func (t Target) WithEvents(sink EventSink) Target {
	if fn, ok := sink.(EventSinkFunc); ok && fn == nil {
		t.events = nil
		return t
	}
	t.events = sink
	return t
}

// WithAttributes attaches an [attr.Reader] for pathspec attribute matching.
func (t Target) WithAttributes(attrs attr.Reader) Target {
	t.attrs = attrs
	return t
}

// WithCaseFold overrides whether the parent workspace folds ASCII letter case.
func (t Target) WithCaseFold(fold bool) Target {
	t.caseFold = fold
	return t
}

// WithLockWaitBound sets the finite lock wait bound used for worktree, index,
// and config locks.
func (t Target) WithLockWaitBound(d time.Duration) Target {
	t.lockWait = d
	t.hasWait = true
	return t
}

// WithHeadRef returns a copy of t whose parent head reference name is headRef
// (defaulting to `"HEAD"` when zero), detaching any attached
// [*worktree.Worktree] whose HeadRef differs.
func (t Target) WithHeadRef(headRef reference.Name) Target {
	if t.mode == targetInvalid {
		return t
	}
	if headRef.IsZero() {
		headRef = reference.MustNewName("HEAD")
	}
	t.headRef = headRef
	if t.wt != nil && headRef != effectiveWorktreeHead(t.wt) {
		t.wt = nil
		if t.mode == targetWorktree {
			t.mode = targetIndex
		}
	}
	return t
}

// HeadRef returns t's effective parent head reference name, defaulting to
// `"HEAD"` when unset.
func (t Target) HeadRef() reference.Name {
	if !t.headRef.IsZero() {
		return t.headRef
	}
	if t.wt != nil {
		return effectiveWorktreeHead(t.wt)
	}
	return reference.MustNewName("HEAD")
}

func (t Target) effectiveWaitBound() time.Duration {
	if t.hasWait {
		return t.lockWait
	}
	return time.Second
}

func (t Target) checkValid(op string, requireWorktree bool) error {
	if t.mode == targetInvalid || t.objs == nil || t.refs == nil {
		return &rulesub.LifecycleRefusedError{
			Check:  "target",
			Detail: fmt.Sprintf("%s requires an initialized submodule.Target", op),
		}
	}
	if t.mode == targetTree {
		if t.tree == nil {
			return &rulesub.LifecycleRefusedError{
				Check:  "target-tree",
				Detail: "nil object.Tree",
			}
		}
		if !t.tree.Format().Valid() {
			return &rulesub.LifecycleRefusedError{
				Check:  "target-tree",
				Detail: "object.Tree has unset hash format",
			}
		}
		if exp := t.format(); exp.Valid() && t.tree.Format() != exp {
			return &repository.InconsistentPartsError{
				Part:           "tree",
				ExpectedFormat: exp,
				ActualFormat:   t.tree.Format(),
				Reason:         "hash format mismatch across target and object.Tree",
			}
		}
	}
	if t.mode == targetIndex && t.idx != nil {
		if !t.idx.Format().Valid() {
			return &rulesub.LifecycleRefusedError{
				Check:  "target-index",
				Detail: "index.Reader has unset hash format",
			}
		}
		if exp := t.format(); exp.Valid() && t.idx.Format() != exp {
			return &repository.InconsistentPartsError{
				Part:           "index",
				ExpectedFormat: exp,
				ActualFormat:   t.idx.Format(),
				Reason:         "hash format mismatch across target and index.Reader",
			}
		}
	}
	if t.hasWait && t.lockWait < 0 {
		return &rulesub.LifecycleRefusedError{
			Check:  "lock-wait-bound",
			Value:  t.lockWait.String(),
			Detail: "LockWaitBound must not be negative",
		}
	}
	if requireWorktree && (t.mode != targetWorktree || t.wt == nil) {
		return &rulesub.LifecycleRefusedError{
			Check:  "target-worktree",
			Detail: fmt.Sprintf("%s requires a live parent *worktree.Worktree target", op),
		}
	}
	return nil
}

func (t Target) requireConfigStore(subject string) (ConfigStore, error) {
	if t.cfg == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "submodule.ConfigStore",
			Subject:    subject,
		}
	}
	cs, ok := t.cfg.(ConfigStore)
	if !ok || cs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "submodule.ConfigStore",
			Subject:    subject,
		}
	}
	return cs, nil
}

func (t Target) requireObjectPersister(subject string) (object.Persister, error) {
	p, ok := object.UnwrapAs[object.Persister](t.objs)
	if !ok || p == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Persister",
			Subject:    subject,
		}
	}
	return p, nil
}

func (t Target) holdParentOperation(ctx context.Context) (context.Context, func(), error) {
	if t.wt == nil {
		return ctx, func() {}, nil
	}
	return t.wt.HoldOperation(ctx, t.effectiveWaitBound())
}

// checkWorkspaceSymlinkSafety checks every prefix component of subPath (and
// subPath itself) in the parent Workspace and Resolver for symbolic-link
// traversal.
func (t Target) checkWorkspaceSymlinkSafety(subName, subPath string) error {
	if subPath == "" {
		return nil
	}
	bg := context.Background()
	if t.wt != nil && t.wt.Workspace() != nil {
		ws := t.wt.Workspace()
		cleaned := strings.Trim(subPath, "/")
		if cleaned != "" {
			parts := strings.Split(cleaned, "/")
			var cur string
			for _, seg := range parts {
				if seg == "" || seg == "." || seg == ".." {
					break
				}
				if cur == "" {
					cur = seg
				} else {
					cur = cur + "/" + seg
				}
				fi, err := ws.Lstat(bg, cur)
				if err != nil {
					break
				}
				if fi.Kind == worktree.KindSymlink {
					return &rulesub.UnsafeDeclarationError{
						Submodule: subName,
						Path:      subPath,
						Cause:     rulesub.UnsafeSymlinkPath,
						Detail:    fmt.Sprintf("submodule path traverses symbolic link %q", cur),
					}
				}
			}
		}
	}
	if t.resolver != nil {
		if _, rErr := t.resolver.ResolveSubmodule(bg, ResolveRequest{
			Name:           subName,
			HasDeclaration: subName != "",
			Path:           subPath,
		}); rErr != nil {
			var uErr *rulesub.UnsafeDeclarationError
			if errors.As(rErr, &uErr) {
				return uErr
			}
		}
	}
	return nil
}

// lookupConfiguredGitDir resolves `submodule.<subName>.gitdir` when subPathCfg
// is true.
//
// When requireMapping is false (for read-only inspection or populated-first
// checks), an absent mapping (`subName` not in allMappings) returns `hasMap ==
// false, err == nil`, whereas any present or lexically invalid mapping always
// returns its validation error.
func (t Target) lookupConfiguredGitDir(
	ctx context.Context,
	subName string,
	subPathCfg bool,
	allMappings map[string]string,
	requireMapping bool,
) (mapping string, origin urlpolicy.Origin, hasMap bool, err error) {
	if !subPathCfg || t.cfg == nil || subName == "" {
		return "", urlpolicy.Origin{}, false, nil
	}
	_, presentInAll := allMappings[subName]
	if !requireMapping && !presentInAll {
		return "", urlpolicy.Origin{}, false, nil
	}
	gm, lErr := t.cfg.LookupGitDir(ctx, subName)
	if lErr != nil {
		return "", gm.URLOrigin, false, lErr
	}
	key := "submodule." + subName + ".gitdir"
	if vErr := rulesub.ValidateConfiguredGitDir(subName, key, gm.Mapping); vErr != nil {
		return "", gm.URLOrigin, false, vErr
	}
	return gm.Mapping, gm.URLOrigin, true, nil
}

func (t Target) format() object.Format {
	if t.hashFmt.Valid() {
		return t.hashFmt
	}
	if fmtObj, ok := object.UnwrapAs[object.Formatter](t.objs); ok {
		return fmtObj.Format()
	}
	return object.SHA1
}

func (t Target) resolveChoice(ctx context.Context, decl rulesub.Declaration, subPath string) (rulesub.Choice, error) {
	if t.cfg == nil {
		ch := rulesub.Choice{Name: decl.Name}
		if decl.HasURL {
			ch.URL = decl.URL
			ch.HasURL = true
			ch.URLOrigin = urlpolicy.Origin{
				Kind:   urlpolicy.OriginSubmodule,
				Source: ".gitmodules",
			}
		}
		if decl.HasUpdate && decl.Update.Valid() && decl.Update.Kind != rulesub.UpdateCommand {
			ch.Update = decl.Update
		}
		if decl.HasIgnore && decl.Ignore.Valid() {
			ch.Ignore = decl.Ignore
		}
		if decl.HasBranch {
			ch.Branch = decl.Branch
			ch.HasBranch = true
		}
		if decl.HasShallow {
			ch.RecommendShallow = decl.Shallow
			ch.HasRecommendShallow = true
		}
		if decl.HasFetchRecurse && decl.FetchRecurse.Valid() {
			ch.FetchRecurse = decl.FetchRecurse
		}
		return ch, nil
	}
	ch, err := t.cfg.ResolveSubmoduleState(ctx, decl, subPath, t.attrs)
	if err != nil {
		return rulesub.Choice{}, err
	}
	if ch.Name == "" {
		ch.Name = decl.Name
	}
	return ch, nil
}

func (t Target) currentBranch(ctx context.Context) (reference.Name, error) {
	headRef := t.HeadRef()
	val, err := t.refs.Lookup(ctx, headRef)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return reference.Name{}, nil
		}
		return reference.Name{}, err
	}
	if val.IsSymbolic() {
		return val.Target(), nil
	}
	return reference.Name{}, nil
}

func (t Target) headCommitAndTree(ctx context.Context) (object.Commit, object.Tree, bool, error) {
	headRef := t.HeadRef()
	res, err := reference.Resolve(ctx, t.refs, headRef)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	if res.Unborn || res.ID.IsAbsent() {
		return nil, nil, false, nil
	}
	obj, err := t.objs.Object(ctx, res.ID)
	if err != nil {
		return nil, nil, false, err
	}
	commit, ok := obj.(object.Commit)
	if !ok {
		return nil, nil, false, &rulesub.LifecycleRefusedError{
			Check:  "head-commit",
			Value:  res.ID.String(),
			Detail: "HEAD does not point to a commit object",
		}
	}
	tr, err := commit.Tree(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	return commit, tr, true, nil
}

func (t Target) readIndex(ctx context.Context) (*index.Index, error) {
	if t.mode == targetIndex && t.idx != nil {
		snap, err := t.idx.ReadIndex(ctx)
		if err != nil {
			return nil, err
		}
		if snap.Present && snap.Index != nil {
			return snap.Index, nil
		}
		return index.New(t.format()), nil
	}
	if t.wt != nil && t.wt.IndexStore() != nil {
		snap, err := t.wt.IndexStore().ReadIndex(ctx)
		if err != nil {
			return nil, err
		}
		if snap.Index != nil {
			return snap.Index, nil
		}
	}
	return index.New(t.format()), nil
}

func (t Target) indexReader() index.Reader {
	if t.mode == targetIndex && t.idx != nil {
		return t.idx
	}
	if t.wt != nil && t.wt.IndexStore() != nil {
		return t.wt.IndexStore()
	}
	return nil
}

func (t Target) readDeclarations(ctx context.Context, src DeclarationSource) (*rulesub.DeclarationSet, error) {
	if !src.Valid() {
		return nil, &rulesub.LifecycleRefusedError{
			Check:  "declaration-source",
			Value:  src.String(),
			Detail: "invalid DeclarationSource",
		}
	}
	switch src {
	case SourceWorkspace:
		if t.wt == nil || t.wt.Workspace() == nil {
			return rulesub.ParseDeclarations(nil, rulesub.ParseOptions{})
		}
		return rulesub.ReadDeclarationsFromWorkspace(ctx, t.wt.Workspace())
	case SourceIndex:
		return rulesub.ReadDeclarationsFromIndex(ctx, t.indexReader(), t.objs)
	case SourceTree:
		if t.mode == targetTree && t.tree != nil {
			return rulesub.ReadDeclarationsFromTree(ctx, t.tree, t.objs)
		}
		_, headTree, ok, err := t.headCommitAndTree(ctx)
		if err != nil {
			return nil, err
		}
		if !ok || headTree == nil {
			return rulesub.ParseDeclarations(nil, rulesub.ParseOptions{})
		}
		return rulesub.ReadDeclarationsFromTree(ctx, headTree, t.objs)
	default:
		// SourceAuto: Workspace -> Index -> Tree.
		if t.wt != nil && t.wt.Workspace() != nil {
			if st, sErr := t.wt.Workspace().Lstat(ctx, ".gitmodules"); sErr == nil && st.Kind == worktree.KindRegular {
				return rulesub.ReadDeclarationsFromWorkspace(ctx, t.wt.Workspace())
			}
		}
		if ir := t.indexReader(); ir != nil {
			idx, err := t.readIndex(ctx)
			if err != nil {
				return nil, err
			}
			if _, ok := idx.EntryStage(".gitmodules", index.StageMerged); ok {
				return rulesub.ReadDeclarationsFromIndex(ctx, ir, t.objs)
			}
		}
		if t.mode == targetTree && t.tree != nil {
			return rulesub.ReadDeclarationsFromTree(ctx, t.tree, t.objs)
		}
		_, headTree, ok, err := t.headCommitAndTree(ctx)
		if err != nil || !ok || headTree == nil {
			return rulesub.ParseDeclarations(nil, rulesub.ParseOptions{})
		}
		return rulesub.ReadDeclarationsFromTree(ctx, headTree, t.objs)
	}
}

type indexGitlink struct {
	Path       string
	Conflicted bool
	RecordedID object.ID
	Stages     []index.Entry
}

// collectIndexGitlinks returns all gitlink paths in idx in bytewise index path
// order, coalescing conflicted stages (1..3) into one record per path.
func collectIndexGitlinks(idx *index.Index) []indexGitlink {
	if idx == nil {
		return nil
	}
	var out []indexGitlink
	byPath := make(map[string]int)
	for _, ent := range idx.Entries() {
		pos, exists := byPath[ent.Path]
		if !exists {
			if ent.Mode != object.ModeGitlink {
				continue
			}
			rec := indexGitlink{
				Path:       ent.Path,
				Conflicted: ent.Stage != index.StageMerged,
				Stages:     []index.Entry{ent},
			}
			if ent.Stage == index.StageMerged {
				rec.RecordedID = ent.ID
			}
			byPath[ent.Path] = len(out)
			out = append(out, rec)
			continue
		}
		out[pos].Stages = append(out[pos].Stages, ent)
		if ent.Stage != index.StageMerged {
			out[pos].Conflicted = true
		} else if ent.Mode == object.ModeGitlink {
			out[pos].RecordedID = ent.ID
		}
	}
	return out
}

func (t Target) collectGitlinks(ctx context.Context, src DeclarationSource) ([]indexGitlink, DeclarationSource, error) {
	if t.mode == targetTree {
		var gitlinks []indexGitlink
		if err := collectTreeGitlinks(ctx, t.objs, t.tree, "", &gitlinks); err != nil {
			return nil, src, err
		}
		effSrc := src
		if effSrc == SourceAuto {
			effSrc = SourceTree
		}
		return gitlinks, effSrc, nil
	}
	if t.mode == targetStores {
		_, headTree, ok, err := t.headCommitAndTree(ctx)
		if err != nil {
			return nil, src, err
		}
		var gitlinks []indexGitlink
		if ok && headTree != nil {
			if err := collectTreeGitlinks(ctx, t.objs, headTree, "", &gitlinks); err != nil {
				return nil, src, err
			}
		}
		effSrc := src
		if effSrc == SourceAuto {
			effSrc = SourceTree
		}
		return gitlinks, effSrc, nil
	}
	idx, err := t.readIndex(ctx)
	if err != nil {
		return nil, src, err
	}
	return collectIndexGitlinks(idx), src, nil
}

func hasCommitterIdentity(id object.Identity) bool {
	return id != (object.Identity{})
}

func hasPathSelector(sel diff.Selector) bool {
	if sel == nil {
		return false
	}
	if fn, ok := sel.(diff.SelectorFunc); ok && fn == nil {
		return false
	}
	return true
}

func validateSubmodulePathSelection(rawPaths []string, sel diff.Selector) error {
	if sel != nil && !hasPathSelector(sel) {
		return &rulesub.LifecycleRefusedError{
			Check:  "path-selection",
			Detail: "Selector must not be a nil SelectorFunc",
		}
	}
	if len(rawPaths) > 0 && hasPathSelector(sel) {
		return &rulesub.LifecycleRefusedError{
			Check:  "path-selection",
			Detail: "Paths and Selector are mutually exclusive",
		}
	}
	return nil
}

// selectGitlinks filters gitlinks in index order using either programmatic
// [diff.Selector] selection or Git pathspec strings.
func selectGitlinks(
	ctx context.Context,
	all []indexGitlink,
	patterns []string,
	sel diff.Selector,
	attrs attr.Reader,
) ([]indexGitlink, error) {
	if err := validateSubmodulePathSelection(patterns, sel); err != nil {
		return nil, err
	}
	if hasPathSelector(sel) {
		var selected []indexGitlink
		for _, gl := range all {
			dec, err := diff.ApplySelector(ctx, sel, diff.SelectInput{
				Path: gl.Path,
				Kind: diff.SubjectSubmodule,
			})
			if err != nil {
				return nil, err
			}
			if dec.Select {
				selected = append(selected, gl)
			}
		}
		return selected, nil
	}
	return selectGitlinksByPathspec(ctx, all, patterns, attrs)
}

// selectGitlinksByPathspec filters gitlinks in index order using Git pathspec
// rules, failing unmatched explicit pathspecs with
// [*rulesub.LifecycleRefusedError].
func selectGitlinksByPathspec(
	ctx context.Context,
	all []indexGitlink,
	patterns []string,
	attrs attr.Reader,
) ([]indexGitlink, error) {
	if len(patterns) == 0 {
		return slices.Clone(all), nil
	}
	ps, err := pathspec.Parse(ctx, "", pathspec.ScopeWholeTree, patterns...)
	if err != nil {
		return nil, err
	}
	perItemMatched := make([]bool, len(patterns))
	singleSpecs := make([]pathspec.Pathspec, len(patterns))
	for i, pat := range patterns {
		sp, pErr := pathspec.Parse(ctx, "", pathspec.ScopeWholeTree, pat)
		if pErr != nil {
			return nil, pErr
		}
		singleSpecs[i] = sp
	}

	var selected []indexGitlink
	for _, gl := range all {
		dec, mErr := ps.Match(ctx, gl.Path, diff.SubjectSubmodule, attrs)
		if mErr != nil {
			return nil, mErr
		}
		if dec.Matched() {
			selected = append(selected, gl)
		}
		for i, sp := range singleSpecs {
			if perItemMatched[i] {
				continue
			}
			sDec, sErr := sp.Match(ctx, gl.Path, diff.SubjectSubmodule, attrs)
			if sErr != nil {
				return nil, sErr
			}
			if sDec.Matched() {
				perItemMatched[i] = true
			}
		}
	}
	for i, matched := range perItemMatched {
		if !matched {
			return nil, &rulesub.LifecycleRefusedError{
				Check:  "pathspec-unmatched",
				Path:   patterns[i],
				Detail: fmt.Sprintf("pathspec %q did not match any submodule known to git", patterns[i]),
			}
		}
	}
	return selected, nil
}

// resolveEffectiveSubmoduleURL resolves rawURL when it begins with "./" or
// "../" against the parent's default remote URL or parent worktree path. When
// forChildRemote is true and the parent's base is a relative local path, one
// "../" per component of subPath is prepended.
func (t Target) resolveEffectiveSubmoduleURL(
	ctx context.Context,
	rawURL string,
	subPath string,
	forChildRemote bool,
) (resolved string, origin urlpolicy.Origin, err error) {
	origin = urlpolicy.Origin{
		Kind:   urlpolicy.OriginSubmodule,
		Source: ".gitmodules",
	}
	if !rulesub.IsRelativeURL(rawURL) {
		return rawURL, origin, nil
	}

	var baseURL string
	if t.cfg != nil {
		br, bErr := t.currentBranch(ctx)
		if bErr != nil {
			return "", origin, bErr
		}
		defRem, rErr := t.cfg.ResolveDefaultRemote(ctx, br)
		if rErr != nil {
			return "", origin, rErr
		}
		if remURL, ok := defRem.URL.Get(); ok && remURL != "" {
			baseURL = remURL
			origin = urlpolicy.Origin{
				Kind:   urlpolicy.OriginSubmodule,
				Source: defRem.URLOrigin.Source,
				Key:    defRem.URLOrigin.Key,
				Base:   baseURL,
			}
		}
	}
	if baseURL == "" && t.wt != nil && t.wt.Path() != "" {
		baseURL = t.wt.Path()
		origin.Base = baseURL
	}
	if baseURL == "" {
		return "", origin, &rulesub.LifecycleRefusedError{
			Check:  "relative-url",
			Path:   subPath,
			Value:  rawURL,
			Detail: "cannot resolve relative submodule URL without a parent remote URL or worktree path",
		}
	}

	upPath := ""
	if forChildRemote {
		up, uErr := rulesub.UpPath(subPath)
		if uErr != nil {
			return "", origin, uErr
		}
		upPath = up
	}
	out, err := rulesub.ResolveRelativeURL(baseURL, rawURL, upPath)
	if err != nil {
		return "", origin, err
	}
	return out, origin, nil
}

func (t Target) checkURLAllowed(ctx context.Context, targetURL string, origin urlpolicy.Origin) error {
	return urlpolicy.Check(ctx, t.urlPolicy, urlpolicy.URLCheckRequest{
		Target: targetURL,
		Origin: origin,
	})
}

func checkDeclarationSafety(decl rulesub.Declaration) error {
	if decl.Safe() {
		return nil
	}
	if decl.Unsafe != nil {
		cp := *decl.Unsafe
		return &cp
	}
	return &rulesub.UnsafeDeclarationError{
		Submodule: decl.Name,
		Path:      decl.Path,
		URL:       decl.URL,
		Detail:    "unsafe submodule declaration",
	}
}
