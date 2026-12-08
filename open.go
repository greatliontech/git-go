// Package git provides the top-level repository acquisition and replication
// entry points for git-go: opening, discovering, initializing, cloning, and
// copying repositories with hermetic pure-Go defaults. All entry points take
// explicit options and never read ambient ~/.gitconfig files, environment
// variables, or external helper programs unless configured by the caller. Use
// gitdir for low-level .git directory inspection or custom store wiring,
// repository and stores/* for in-memory or non-filesystem repositories, and
// porcelain/*, worktree, revision, diff, merge, transport, config, or host for
// post-open operations.
//
// # Start Here
//
//   - [Open] and [Discover]: open an existing on-disk repository at a known
//     path or locate one by walking upward from a working directory.
//   - [Init]: initialize a new on-disk repository with explicit hash format,
//     initial branch, and layout options.
//   - [Clone]: clone a remote or local source repository into a new on-disk
//     directory.
//   - [CloneInto]: populate an arbitrary target store or repository from a
//     clone source without requiring a .git filesystem layout.
//   - [Copy]: replicate references and objects symmetrically between any two
//     repository endpoints.
package git

import (
	"context"
	"slices"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

// OpenOptions configures [Open] using plain scalar fields and explicit
// capability hooks paired with [DefaultOpenOptions].
type OpenOptions struct {
	Resolve            gitdir.ResolveOptions
	Trust              gitdir.TrustFunc
	URLPolicy          urlpolicy.Policy
	TreeSupplier       gitdir.TreeSupplier
	RefBackend         gitdir.RefBackend
	RefStoragePayload  opt.Val[string]
	RefStorageOrigin   urlpolicy.Origin
	Objects            gitdir.ObjectOptions
	References         gitdir.ReferenceOptions
	Index              gitdir.IndexOptions
	Workspace          wtfs.Options
	Repository         repository.Options
	EnableReplacements bool
	Ignore             worktree.Ignore
	Filter             worktree.Filter
}

// DefaultOpenOptions returns standard hermetic [OpenOptions] delegating to
// [gitdir.DefaultOpenOptions] with zero ambient configuration or host lookups.
func DefaultOpenOptions() OpenOptions {
	def := gitdir.DefaultOpenOptions()
	return OpenOptions{
		Resolve:    def.Resolve,
		Objects:    def.Objects,
		References: def.References,
		Index:      def.Index,
		Workspace:  def.Workspace,
		Repository: def.Repository,
	}
}

func (o OpenOptions) toGitdir() gitdir.OpenOptions {
	return gitdir.OpenOptions{
		Resolve:            o.Resolve,
		Trust:              o.Trust,
		URLPolicy:          o.URLPolicy,
		TreeSupplier:       o.TreeSupplier,
		RefBackend:         o.RefBackend,
		RefStoragePayload:  o.RefStoragePayload,
		RefStorageOrigin:   o.RefStorageOrigin,
		Objects:            o.Objects,
		References:         o.References,
		Index:              o.Index,
		Workspace:          o.Workspace,
		Repository:         o.Repository,
		EnableReplacements: o.EnableReplacements,
		Ignore:             o.Ignore,
		Filter:             o.Filter,
	}
}

// Open opens an existing on-disk Git repository at path without upward
// directory walking or ambient configuration loading.
func Open(ctx context.Context, path string, opts OpenOptions) (*repository.Repository, error) {
	if ctx == nil {
		panic("git: nil context.Context in Open is misuse")
	}
	return gitdir.Open(ctx, path, opts.toGitdir())
}

// DiscoverOptions configures [Discover] using plain scalar fields paired with
// [DefaultDiscoverOptions].
type DiscoverOptions struct {
	GitDir             opt.Val[string]
	WorktreeDir        opt.Val[string]
	CommonDir          opt.Val[string]
	ObjectsDir         opt.Val[string]
	CeilingDirs        []string
	LiteralCeilingDirs []string
	AcrossFilesystem   bool
	NoImplicitWorktree bool
	Trust              gitdir.TrustFunc
}

// DefaultDiscoverOptions returns standard [DiscoverOptions].
func DefaultDiscoverOptions() DiscoverOptions {
	return DiscoverOptions{}
}

// Discover locates an enclosing Git repository layout starting at startPath
// according to opts.
func Discover(ctx context.Context, startPath string, opts DiscoverOptions) (gitdir.Layout, error) {
	if ctx == nil {
		panic("git: nil context.Context in Discover is misuse")
	}
	return gitdir.Discover(ctx, startPath, gitdir.DiscoverOptions{
		GitDir:             opts.GitDir,
		WorktreeDir:        opts.WorktreeDir,
		CommonDir:          opts.CommonDir,
		ObjectsDir:         opts.ObjectsDir,
		CeilingDirs:        slices.Clone(opts.CeilingDirs),
		LiteralCeilingDirs: slices.Clone(opts.LiteralCeilingDirs),
		AcrossFilesystem:   opts.AcrossFilesystem,
		NoImplicitWorktree: opts.NoImplicitWorktree,
		Trust:              opts.Trust,
	})
}

// InitOptions configures [Init] using plain scalar fields paired with
// [DefaultInitOptions].
type InitOptions struct {
	Bare                bool
	SeparateGitDir      string
	Format              object.Format
	RefBackend          gitdir.RefBackend
	RefStoragePayload   opt.Val[string]
	RefStorageOrigin    urlpolicy.Origin
	SubmodulePathConfig bool
	InitialBranch       reference.Name
	InitialConfig       []config.Entry
	Capabilities        gitdir.FilesystemCapabilities
	InitialRefs         []reference.Update
	ExtraFiles          []gitdir.ExtraFile
	Alternates          []string
	Adoption            gitdir.AdoptionOptions
	ChildDestinations   []gitdir.ChildDestination
	Populate            gitdir.PopulateFunc
	Open                OpenOptions
}

// DefaultInitOptions returns standard hermetic [InitOptions] (`Format: object.SHA1`,
// `RefBackend: gitdir.RefBackendFiles`, `InitialBranch: "refs/heads/master"`,
// standard filesystem capabilities, and [DefaultOpenOptions]).
func DefaultInitOptions() InitOptions {
	def := gitdir.DefaultInitOptions()
	return InitOptions{
		Format:        def.Format,
		RefBackend:    def.RefBackend,
		InitialBranch: def.InitialBranch,
		Capabilities:  def.Capabilities,
		Open:          DefaultOpenOptions(),
	}
}

// Init creates and opens a new on-disk Git repository at path.
func Init(ctx context.Context, path string, opts InitOptions) (*repository.Repository, error) {
	if ctx == nil {
		panic("git: nil context.Context in Init is misuse")
	}
	gdOpts := gitdir.InitOptions{
		Bare:                opts.Bare,
		SeparateGitDir:      opts.SeparateGitDir,
		Format:              opts.Format,
		RefBackend:          opts.RefBackend,
		RefStoragePayload:   opts.RefStoragePayload,
		RefStorageOrigin:    opts.RefStorageOrigin,
		SubmodulePathConfig: opts.SubmodulePathConfig,
		InitialBranch:       opts.InitialBranch,
		InitialConfig:       slices.Clone(opts.InitialConfig),
		Capabilities:        opts.Capabilities,
		InitialRefs:         slices.Clone(opts.InitialRefs),
		ExtraFiles:          slices.Clone(opts.ExtraFiles),
		Alternates:          slices.Clone(opts.Alternates),
		Adoption:            opts.Adoption,
		ChildDestinations:   slices.Clone(opts.ChildDestinations),
		Populate:            opts.Populate,
		Open:                opts.Open.toGitdir(),
	}
	return gitdir.Init(ctx, path, gdOpts)
}
