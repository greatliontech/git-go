package clone

import (
	"context"
	"fmt"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

// Profile selects between the default atomic populated-creation guarantee and
// exact Git-compatible phased publication.
type Profile uint8

const (
	// ProfileAtomic publishes the initialized repository only after fetch,
	// dissociation, configuration, checkout, and submodule population succeed,
	// cleaning up newly created directories on any failure.
	ProfileAtomic Profile = iota

	// ProfileExactGit publishes the populated repository before initial checkout,
	// retaining the openable repository if checkout fails via
	// [*CompatibleCheckoutError].
	ProfileExactGit
)

// Valid reports whether p is a defined [Profile].
func (p Profile) Valid() bool {
	return p <= ProfileExactGit
}

// String returns `"atomic"` or `"exact-git"`.
func (p Profile) String() string {
	switch p {
	case ProfileAtomic:
		return "atomic"
	case ProfileExactGit:
		return "exact-git"
	default:
		return fmt.Sprintf("clone-profile(%d)", uint8(p))
	}
}

// LocalCloneMode selects local repository object acquisition policy.
type LocalCloneMode uint8

const (
	// LocalAuto adopts objects with hard-link-else-copy fallback when Source is
	// a plain non-shallow local repository path, and uses transport fetch for
	// URLs (`://`) or shallow local sources.
	LocalAuto LocalCloneMode = iota
	// LocalExplicit (`--local`) requires hard-links on a non-shallow local path.
	LocalExplicit
	// LocalNoHardlinks (`--no-hardlinks`) copies object files without hard-linking.
	LocalNoHardlinks
	// LocalShared (`--shared`) writes `<src>/objects` to `objects/info/alternates`
	// instead of adopting object files when in effective local mode.
	LocalShared
	// LocalTransport (`--no-local`) disables local object adoption and uses
	// transport fetch.
	LocalTransport
)

// Valid reports whether m is a defined [LocalCloneMode].
func (m LocalCloneMode) Valid() bool {
	return m <= LocalTransport
}

// String returns the canonical name of m.
func (m LocalCloneMode) String() string {
	switch m {
	case LocalAuto:
		return "auto"
	case LocalExplicit:
		return "local"
	case LocalNoHardlinks:
		return "no-hardlinks"
	case LocalShared:
		return "shared"
	case LocalTransport:
		return "transport"
	default:
		return fmt.Sprintf("local-clone-mode(%d)", uint8(m))
	}
}

// ShallowSourcePolicy selects how directory [Clone] handles cloning from a
// shallow source repository.
type ShallowSourcePolicy uint8

const (
	// ShallowSourceDefault defers to `Transfer.RejectShallowRemote` when true,
	// otherwise `clone.rejectShallow` from configuration (default allow).
	ShallowSourceDefault ShallowSourcePolicy = iota
	// ShallowSourceAllow explicitly permits cloning from a shallow source,
	// overriding `clone.rejectShallow=true` in configuration.
	ShallowSourceAllow
	// ShallowSourceReject refuses cloning from a shallow local or remote source
	// (`ErrPreconditionFailed`).
	ShallowSourceReject
)

// Valid reports whether p is a defined [ShallowSourcePolicy].
func (p ShallowSourcePolicy) Valid() bool {
	return p <= ShallowSourceReject
}

// String returns `"default"`, `"allow"`, or `"reject"`.
func (p ShallowSourcePolicy) String() string {
	switch p {
	case ShallowSourceDefault:
		return "default"
	case ShallowSourceAllow:
		return "allow"
	case ShallowSourceReject:
		return "reject"
	default:
		return fmt.Sprintf("shallow-source-policy(%d)", uint8(p))
	}
}

// SubmoduleFilterPolicy selects whether recursive submodule initialization
// during [Clone] inherits the superproject's object filter.
type SubmoduleFilterPolicy uint8

const (
	// SubmoduleFilterDefault defers to `clone.filterSubmodules` in configuration.
	SubmoduleFilterDefault SubmoduleFilterPolicy = iota
	// SubmoduleFilterDisabled disables inheriting the superproject object filter
	// into recursive submodules even when `clone.filterSubmodules=true`.
	SubmoduleFilterDisabled
	// SubmoduleFilterInherit passes the superproject's object filter to recursive
	// submodules (requiring both `RecurseSubmodules` and a non-empty `Transfer`
	// filter).
	SubmoduleFilterInherit
)

// Valid reports whether p is a defined [SubmoduleFilterPolicy].
func (p SubmoduleFilterPolicy) Valid() bool {
	return p <= SubmoduleFilterInherit
}

// String returns `"default"`, `"disabled"`, or `"inherit"`.
func (p SubmoduleFilterPolicy) String() string {
	switch p {
	case SubmoduleFilterDefault:
		return "default"
	case SubmoduleFilterDisabled:
		return "disabled"
	case SubmoduleFilterInherit:
		return "inherit"
	default:
		return fmt.Sprintf("submodule-filter-policy(%d)", uint8(p))
	}
}

// ReferenceRepository specifies a required (`--reference`) or optional
// (`--reference-if-able`) alternate object repository for [Clone].
type ReferenceRepository struct {
	Path     string
	Optional bool
}

// ConfigStore abstracts default template-directory lookup, initial `-c`
// configuration editing, clone setting resolution, and final configuration
// writing for directory [Clone] without coupling `porcelain/clone` to
// `.gitconfig` codecs or OS directory paths.
//
// `*config/remote.RepositoryConfigStore` satisfies ConfigStore implicitly.
type ConfigStore interface {
	settings.CloneConfigSession
	DefaultTemplateDir(ctx context.Context) (string, error)
}

// DirectoryConfigOpener is an optional capability on [ConfigStore] implemented
// by directory-backed configuration stores (such as
// `*config/remote.RepositoryConfigStore`) to open a
// [settings.CloneConfigSession] over a staged clone's `commonDir` and `gitDir`
// while preserving base configuration sources or custom backends.
type DirectoryConfigOpener interface {
	OpenCloneSession(commonDir, gitDir string) settings.CloneConfigSession
}

// SubmoduleHooks supplies optional submodule configuration and cloning adapters
// for recursive submodule initialization during [Clone].
type SubmoduleHooks struct {
	ParentConfigOpener func(commonDir, gitDir string) submodule.ConfigStore
	ChildConfigOpener  submodule.ChildConfigOpener
	Cloner             submodule.Cloner
}

// StepStatus records whether a phased step in [Clone] completed, was skipped,
// or failed.
type StepStatus uint8

const (
	// StepCompleted reports that the clone phase finished.
	StepCompleted StepStatus = iota + 1
	// StepSkipped reports that the clone phase was skipped.
	StepSkipped
	// StepFailed reports that the clone phase failed.
	StepFailed
)

// Valid reports whether s is a defined non-zero [StepStatus].
func (s StepStatus) Valid() bool {
	return s >= StepCompleted && s <= StepFailed
}

// String returns `"completed"`, `"skipped"`, or `"failed"`.
func (s StepStatus) String() string {
	switch s {
	case 0:
		return "unset"
	case StepCompleted:
		return "completed"
	case StepSkipped:
		return "skipped"
	case StepFailed:
		return "failed"
	default:
		return fmt.Sprintf("step-status(%d)", uint8(s))
	}
}

// StepRecord summarizes one completed, skipped, or failed phase of [Clone].
type StepRecord struct {
	Phase  string
	Status StepStatus
	Detail string
}

// Options configures directory-backed [Clone] using plain scalar fields paired
// with [DefaultOptions].
type Options struct {
	Profile               Profile
	Source                string
	Destination           string
	Dial                  transport.DialOptions
	Transfer              remote.FetchTransferOptions
	Config                ConfigStore
	Format                object.Format
	RefBackend            gitdir.RefBackend
	SeparateGitDir        string
	Bare                  bool
	Mirror                bool
	NoCheckout            bool
	RemoteName            string
	InitialBranch         reference.Name
	Branch                string
	BranchRef             reference.Name
	Revision              string
	RevisionID            object.ID
	BranchScope           BranchScope
	ShallowSource         ShallowSourcePolicy
	TagMode               settings.TagFollowMode
	Sparse                bool
	TemplateDir           string
	NoTemplate            bool
	InitialConfig         []config.Entry
	LocalMode             LocalCloneMode
	ReferenceRepositories []ReferenceRepository
	Dissociate            bool
	RecurseSubmodules     bool
	RecursePathspecs      []string
	ShallowSubmodules     bool
	RemoteSubmodules      bool
	SubmoduleFilter       SubmoduleFilterPolicy
	SubmoduleJobs         int
	SubmoduleJobsHostCPUs bool
	HostCPUs              int
	Submodule             SubmoduleHooks
	Capabilities          gitdir.FilesystemCapabilities
	Workspace             wtfs.Options
	Trust                 gitdir.TrustFunc
	TreeSupplier          gitdir.TreeSupplier
	Ignore                worktree.Ignore
	Filter                worktree.Filter
	Validator             reference.Validator
	ObjectValidator       object.Validator
	GlobCompiler          pattern.GlobCompiler
	SparsePatternParser   pattern.PathPatternParser
	Committer             object.Identity
	HistoryMessage        string
	LockWaitBound         time.Duration
	Events                EventSink
}

func defaultCloneDialOptions() transport.DialOptions {
	dial := defaultPopulateDialOptions()
	localOpts := gitdir.DefaultLocalCarrierOptions()
	localOpts.SparsePatternParser = wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions())
	dial.Carriers = dial.Carriers.WithCarrier("file", gitdir.NewLocalCarrier(localOpts))
	return dial
}

// DefaultOptions returns standard hermetic [Options] with
// `ProfileAtomic`, `Format: object.SHA1`, `gitdir.RefBackendFiles`, `LocalAuto`,
// `HostCPUs: 1`, standard filesystem/workspace capabilities, pure-Go transport
// carriers (including in-process local repository dialing), and
// [remote.DefaultFetchTransferOptions].
func DefaultOptions() Options {
	defInit := gitdir.DefaultInitOptions()
	return Options{
		Profile:             ProfileAtomic,
		Format:              object.SHA1,
		RefBackend:          gitdir.RefBackendFiles,
		LocalMode:           LocalAuto,
		HostCPUs:            1,
		Capabilities:        defInit.Capabilities,
		Workspace:           defInit.Open.Workspace,
		Dial:                defaultCloneDialOptions(),
		Transfer:            remote.DefaultFetchTransferOptions(),
		SparsePatternParser: wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions()),
	}
}

// Result summarizes the opened [repository.Repository], optional
// [worktree.Worktree], `HEAD` state, local-adoption/alternate/dissociation
// decisions, [PopulateResult], configuration keys edited, and submodule
// outcomes of [Clone].
type Result struct {
	Repository         *repository.Repository
	Worktree           *worktree.Worktree
	Profile            Profile
	EffectiveLocal     bool
	UsedObjectAdoption bool
	Alternates         []string
	SkippedReferences  []string
	DissociatedObjects int
	TemplateDirUsed    string
	Populate           PopulateResult
	EditedConfigKeys   []string
	SubmoduleInit      *submodule.InitResult
	SubmoduleUpdate    *submodule.UpdateResult
	Notices            []string
	Steps              []StepRecord
}

func validateCloneOptionsPreflight(opts Options) error {
	if !opts.Profile.Valid() {
		return &InvalidOptionsError{Operation: "Clone", Option: "Profile", Value: opts.Profile.String(), Reason: "unknown Profile"}
	}
	if !opts.LocalMode.Valid() {
		return &InvalidOptionsError{Operation: "Clone", Option: "LocalMode", Value: opts.LocalMode.String(), Reason: "unknown LocalCloneMode"}
	}
	if opts.RefBackend != gitdir.RefBackendUnset && !opts.RefBackend.Valid() {
		return &InvalidOptionsError{Operation: "Clone", Option: "RefBackend", Value: opts.RefBackend.String(), Reason: "unknown gitdir.RefBackend"}
	}
	if !opts.BranchScope.Valid() {
		return &InvalidOptionsError{Operation: "Clone", Option: "BranchScope", Value: opts.BranchScope.String(), Reason: "unknown BranchScope"}
	}
	if !opts.ShallowSource.Valid() {
		return &InvalidOptionsError{Operation: "Clone", Option: "ShallowSource", Value: opts.ShallowSource.String(), Reason: "unknown ShallowSourcePolicy"}
	}
	if !opts.SubmoduleFilter.Valid() {
		return &InvalidOptionsError{Operation: "Clone", Option: "SubmoduleFilter", Value: opts.SubmoduleFilter.String(), Reason: "unknown SubmoduleFilterPolicy"}
	}
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return &InvalidOptionsError{Operation: "Clone", Option: "Format", Reason: "unknown object.Format"}
	}
	if !opts.TagMode.Valid() {
		return &InvalidOptionsError{Operation: "Clone", Option: "TagMode", Reason: "unknown TagFollowMode"}
	}
	if opts.Destination == "" {
		return &InvalidOptionsError{Operation: "Clone", Option: "Destination", Reason: "Destination directory is required"}
	}
	if opts.Source == "" {
		return &InvalidOptionsError{Operation: "Clone", Option: "Source", Reason: "Source is required"}
	}
	if opts.Transfer.Depth.Deepen < 0 {
		return &InvalidOptionsError{Operation: "Clone", Option: "Transfer.Depth.Deepen", Value: fmt.Sprintf("%d", opts.Transfer.Depth.Deepen), Reason: "Deepen must be non-negative"}
	}
	if opts.LockWaitBound < 0 {
		return &InvalidOptionsError{Operation: "Clone", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		return &InvalidOptionsError{Operation: "Clone", Option: "SparsePatternParser", Reason: "typed-nil PathPatternParserFunc"}
	}
	if (opts.Bare || opts.Mirror) && opts.SeparateGitDir != "" {
		return &InvalidOptionsError{Operation: "Clone", Option: "SeparateGitDir", Reason: "SeparateGitDir cannot be combined with Bare or Mirror"}
	}
	if (opts.Bare || opts.Mirror) && opts.NoCheckout {
		return &InvalidOptionsError{Operation: "Clone", Option: "NoCheckout", Reason: "NoCheckout cannot be combined with Bare or Mirror"}
	}
	if opts.NoTemplate && opts.TemplateDir != "" {
		return &InvalidOptionsError{Operation: "Clone", Option: "NoTemplate", Reason: "TemplateDir and NoTemplate are mutually exclusive"}
	}
	for _, ic := range opts.InitialConfig {
		if ic.Key.Section() == "" || ic.Key.Name() == "" {
			return &InvalidOptionsError{Operation: "Clone", Option: "InitialConfig.Key", Value: ic.Key.String(), Reason: "initial config key must have non-empty section and name"}
		}
	}
	if err := validateTargetSelectionOptions("Clone", opts.Branch, opts.BranchRef, opts.Revision, opts.RevisionID, opts.Mirror); err != nil {
		return err
	}
	effFilter, fErr := resolveCloneEffectiveFilterSpec("Clone", opts.Transfer)
	if fErr != nil {
		return fErr
	}
	hasTransferDepth := opts.Transfer.Depth.Deepen > 0 || opts.Transfer.Depth.DeepenSince.IsSet() || len(opts.Transfer.Depth.DeepenNot) > 0
	if opts.Transfer.BundleURI != "" && hasTransferDepth {
		return &InvalidOptionsError{Operation: "Clone", Option: "Transfer.BundleURI", Reason: "explicit BundleURI cannot be combined with shallow depth options"}
	}
	if opts.SubmoduleFilter == SubmoduleFilterInherit {
		if !opts.RecurseSubmodules {
			return &InvalidOptionsError{Operation: "Clone", Option: "SubmoduleFilter", Reason: "SubmoduleFilterInherit requires RecurseSubmodules"}
		}
		if effFilter == "" {
			return &InvalidOptionsError{Operation: "Clone", Option: "SubmoduleFilter", Reason: "SubmoduleFilterInherit requires an object filter"}
		}
	}
	if opts.SubmoduleJobsHostCPUs && opts.SubmoduleJobs != 0 {
		return &InvalidOptionsError{Operation: "Clone", Option: "SubmoduleJobs", Reason: "SubmoduleJobs and SubmoduleJobsHostCPUs are mutually exclusive"}
	}
	if opts.SubmoduleJobs < 0 {
		return &InvalidOptionsError{Operation: "Clone", Option: "SubmoduleJobs", Value: fmt.Sprintf("%d", opts.SubmoduleJobs), Reason: "SubmoduleJobs must be non-negative"}
	}
	return nil
}

// Clone initializes a directory-backed repository at `opts.Destination`,
// applies templates and initial configuration, acquires objects via local
// adoption, alternates, or transport fetch, runs [Populate], dissociates
// alternates when requested, configures cone sparse-checkout when requested,
// performs initial worktree checkout under `opts.Profile`, and recursively
// initializes submodules when requested.
func Clone(ctx context.Context, opts Options) (Result, error) {
	if ctx == nil {
		panic("clone: nil context.Context in Clone is misuse")
	}
	if err := validateCloneOptionsPreflight(opts); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return executeDirectoryClone(ctx, opts)
}
