package git

import (
	"context"
	"slices"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/config/settings"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/porcelain/clone"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

func defaultPureGoDialOptions() transport.DialOptions {
	dial := transport.DefaultDialOptions()
	dial.UserInitiated = true
	localOpts := gitdir.DefaultLocalCarrierOptions()
	localOpts.SparsePatternParser = wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions())
	localCarrier := gitdir.NewLocalCarrier(localOpts)
	dial.Carriers = remote.NewPureGoNetworkCarriers(
		transport.CarrierEntry{Name: "file", Carrier: localCarrier},
	)
	return dial
}

// CloneOptions configures directory-backed [Clone] using plain scalar fields
// paired with [DefaultCloneOptions].
type CloneOptions struct {
	Profile               clone.Profile
	Dial                  transport.DialOptions
	Transfer              remote.FetchTransferOptions
	Config                clone.ConfigStore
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
	BranchScope           clone.BranchScope
	ShallowSource         clone.ShallowSourcePolicy
	TagMode               settings.TagFollowMode
	Sparse                bool
	TemplateDir           string
	NoTemplate            bool
	InitialConfig         []config.Entry
	LocalMode             clone.LocalCloneMode
	ReferenceRepositories []clone.ReferenceRepository
	Dissociate            bool
	RecurseSubmodules     bool
	RecursePathspecs      []string
	ShallowSubmodules     bool
	RemoteSubmodules      bool
	SubmoduleFilter       clone.SubmoduleFilterPolicy
	SubmoduleJobs         int
	SubmoduleJobsHostCPUs bool
	HostCPUs              int
	Submodule             clone.SubmoduleHooks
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
	Events                clone.EventSink
}

// DefaultCloneOptions returns standard hermetic [CloneOptions] using pure-Go
// transport carriers (including in-process local repository dialing) and
// destination-local `.git/config` persistence without reading ambient user or
// system configuration files or OS environment variables.
func DefaultCloneOptions() CloneOptions {
	def := clone.DefaultOptions()
	return CloneOptions{
		Profile:             def.Profile,
		Format:              def.Format,
		RefBackend:          def.RefBackend,
		LocalMode:           def.LocalMode,
		HostCPUs:            def.HostCPUs,
		Capabilities:        def.Capabilities,
		Workspace:           def.Workspace,
		Dial:                defaultPureGoDialOptions(),
		Transfer:            def.Transfer,
		SparsePatternParser: def.SparsePatternParser,
		Config:              cfgremote.NewRepositoryConfigStore(cfgremote.DefaultRepositoryConfigStoreOptions()),
		Submodule: clone.SubmoduleHooks{
			ParentConfigOpener: func(commonDir, gitDir string) submodule.ConfigStore {
				return cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
					CommonDir: commonDir,
					GitDir:    gitDir,
				})
			},
			ChildConfigOpener: submodule.ChildConfigOpenerFunc(func(commonDir, gitDir string) submodule.ConfigReader {
				return cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
					CommonDir: commonDir,
					GitDir:    gitDir,
				})
			}),
		},
	}
}

// CloneResult holds the opened [repository.Repository], optional
// [worktree.Worktree], and structured [clone.Result] produced by [Clone].
type CloneResult struct {
	clone.Result
}

// Clone clones source into a new directory-backed repository at destination.
func Clone(ctx context.Context, source, destination string, opts CloneOptions) (CloneResult, error) {
	if ctx == nil {
		panic("git: nil context.Context in Clone is misuse")
	}
	res, err := clone.Clone(ctx, clone.Options{
		Profile:               opts.Profile,
		Source:                source,
		Destination:           destination,
		Dial:                  opts.Dial,
		Transfer:              opts.Transfer,
		Config:                opts.Config,
		Format:                opts.Format,
		RefBackend:            opts.RefBackend,
		SeparateGitDir:        opts.SeparateGitDir,
		Bare:                  opts.Bare,
		Mirror:                opts.Mirror,
		NoCheckout:            opts.NoCheckout,
		RemoteName:            opts.RemoteName,
		InitialBranch:         opts.InitialBranch,
		Branch:                opts.Branch,
		BranchRef:             opts.BranchRef,
		Revision:              opts.Revision,
		RevisionID:            opts.RevisionID,
		BranchScope:           opts.BranchScope,
		ShallowSource:         opts.ShallowSource,
		TagMode:               opts.TagMode,
		Sparse:                opts.Sparse,
		TemplateDir:           opts.TemplateDir,
		NoTemplate:            opts.NoTemplate,
		InitialConfig:         slices.Clone(opts.InitialConfig),
		LocalMode:             opts.LocalMode,
		ReferenceRepositories: slices.Clone(opts.ReferenceRepositories),
		Dissociate:            opts.Dissociate,
		RecurseSubmodules:     opts.RecurseSubmodules,
		RecursePathspecs:      slices.Clone(opts.RecursePathspecs),
		ShallowSubmodules:     opts.ShallowSubmodules,
		RemoteSubmodules:      opts.RemoteSubmodules,
		SubmoduleFilter:       opts.SubmoduleFilter,
		SubmoduleJobs:         opts.SubmoduleJobs,
		SubmoduleJobsHostCPUs: opts.SubmoduleJobsHostCPUs,
		HostCPUs:              opts.HostCPUs,
		Submodule:             opts.Submodule,
		Capabilities:          opts.Capabilities,
		Workspace:             opts.Workspace,
		Trust:                 opts.Trust,
		TreeSupplier:          opts.TreeSupplier,
		Ignore:                opts.Ignore,
		Filter:                opts.Filter,
		Validator:             opts.Validator,
		ObjectValidator:       opts.ObjectValidator,
		GlobCompiler:          opts.GlobCompiler,
		SparsePatternParser:   opts.SparsePatternParser,
		Committer:             opts.Committer,
		HistoryMessage:        opts.HistoryMessage,
		LockWaitBound:         opts.LockWaitBound,
		Events:                opts.Events,
	})
	return CloneResult{Result: res}, err
}

// CloneIntoOptions configures `.git`-free store-agnostic [CloneInto] using
// plain scalar fields paired with [DefaultCloneIntoOptions].
type CloneIntoOptions struct {
	DisplaySourceURL      string
	Dial                  transport.DialOptions
	Transfer              remote.FetchTransferOptions
	RemoteName            string
	InitialBranch         reference.Name
	Branch                string
	BranchRef             reference.Name
	Revision              string
	RevisionID            object.ID
	Bare                  bool
	Mirror                bool
	NoCheckout            bool
	BranchScope           clone.BranchScope
	TagMode               settings.TagFollowMode
	Sparse                bool
	ObjectsAlreadyAdopted bool
	RecurseSubmodules     bool
	RecursePathspecs      []string
	StickyRecursiveClone  bool
	SubmoduleResolver     submodule.Resolver
	SubmoduleConfig       submodule.ConfigStore
	SubmoduleCloner       submodule.Cloner
	SubmoduleJobs         int
	RemoteSubmodules      bool
	ShallowSubmodules     bool
	FilterSubmodules      bool
	BeforeCheckout        func(ctx context.Context, proposed clone.ProposedConfig) error
	Validator             reference.Validator
	GlobCompiler          pattern.GlobCompiler
	SparsePatternParser   pattern.PathPatternParser
	Committer             object.Identity
	HistoryMessage        string
	CheckoutLockWaitBound time.Duration
	Events                clone.EventSink
}

// DefaultCloneIntoOptions returns standard hermetic [CloneIntoOptions] using
// pure-Go transport carriers (`RemoteName: "origin"`,
// `InitialBranch: "refs/heads/master"`).
func DefaultCloneIntoOptions() CloneIntoOptions {
	def := clone.DefaultPopulateOptions()
	return CloneIntoOptions{
		RemoteName:          def.RemoteName,
		InitialBranch:       def.InitialBranch,
		Dial:                defaultPureGoDialOptions(),
		Transfer:            def.Transfer,
		SparsePatternParser: def.SparsePatternParser,
	}
}

// CloneIntoResult holds the populated [repository.Repository], optional
// [worktree.Worktree], and structured [clone.PopulateResult] returned by
// [CloneInto].
type CloneIntoResult struct {
	Repository *repository.Repository
	Worktree   *worktree.Worktree
	Populate   clone.PopulateResult
}

// CloneInto populates an already-assembled [clone.PopulateTarget] (in-memory,
// database-backed, or custom-store) from src without requiring an on-disk
// `.git` directory or `.gitconfig` file.
func CloneInto(ctx context.Context, src clone.Source, target clone.PopulateTarget, opts CloneIntoOptions) (CloneIntoResult, error) {
	if ctx == nil {
		panic("git: nil context.Context in CloneInto is misuse")
	}
	res, err := clone.Populate(ctx, src, target, clone.PopulateOptions{
		DisplaySourceURL:      opts.DisplaySourceURL,
		Dial:                  opts.Dial,
		Transfer:              opts.Transfer,
		RemoteName:            opts.RemoteName,
		InitialBranch:         opts.InitialBranch,
		Branch:                opts.Branch,
		BranchRef:             opts.BranchRef,
		Revision:              opts.Revision,
		RevisionID:            opts.RevisionID,
		Bare:                  opts.Bare,
		Mirror:                opts.Mirror,
		NoCheckout:            opts.NoCheckout,
		BranchScope:           opts.BranchScope,
		TagMode:               opts.TagMode,
		Sparse:                opts.Sparse,
		ObjectsAlreadyAdopted: opts.ObjectsAlreadyAdopted,
		RecurseSubmodules:     opts.RecurseSubmodules,
		RecursePathspecs:      slices.Clone(opts.RecursePathspecs),
		StickyRecursiveClone:  opts.StickyRecursiveClone,
		SubmoduleResolver:     opts.SubmoduleResolver,
		SubmoduleConfig:       opts.SubmoduleConfig,
		SubmoduleCloner:       opts.SubmoduleCloner,
		SubmoduleJobs:         opts.SubmoduleJobs,
		RemoteSubmodules:      opts.RemoteSubmodules,
		ShallowSubmodules:     opts.ShallowSubmodules,
		FilterSubmodules:      opts.FilterSubmodules,
		BeforeCheckout:        opts.BeforeCheckout,
		Validator:             opts.Validator,
		GlobCompiler:          opts.GlobCompiler,
		SparsePatternParser:   opts.SparsePatternParser,
		Committer:             opts.Committer,
		HistoryMessage:        opts.HistoryMessage,
		CheckoutLockWaitBound: opts.CheckoutLockWaitBound,
		Events:                opts.Events,
	})
	return CloneIntoResult{
		Repository: target.Repository(),
		Worktree:   target.Worktree(),
		Populate:   res,
	}, err
}
