package settings

import (
	"context"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// CloneConfigSession abstracts initial configuration editing, clone setting
// resolution, and final configuration writing for a single target clone
// repository.
type CloneConfigSession interface {
	ApplyInitialCloneConfig(ctx context.Context, req InitialCloneConfigRequest) error
	ReadCloneConfig(ctx context.Context, req ReadCloneConfigRequest) (CloneConfigSnapshot, error)
	ApplyFinalCloneConfig(ctx context.Context, req FinalCloneConfigRequest) ([]string, error)
}

// InitialCloneConfigRequest specifies template and initial configuration
// entries applied to a newly initialized clone before population.
type InitialCloneConfigRequest struct {
	TemplateConfig []byte
	InitialEntries []config.Entry
	WaitBound      time.Duration
}

// ReadCloneConfigRequest specifies inputs for resolving effective clone
// settings across system/global/template/initial configuration scopes.
type ReadCloneConfigRequest struct {
	TemplateConfig []byte
	InitialEntries []config.Entry
	RawSourceURL   string
	Format         object.Format
	Events         transport.EventSink
}

// CloneConfigSnapshot holds effective clone settings resolved prior to
// repository population.
type CloneConfigSnapshot struct {
	DefaultRemoteName    string
	DefaultBranch        reference.Name
	RejectShallow        bool
	HasRejectShallow     bool
	FilterSubmodules     bool
	HasFilterSubmodules  bool
	SubmoduleJobs        int
	HasSubmoduleJobs     bool
	StickyRecursiveClone bool
	BundleURIEnabled     bool
	EffectiveSourceURL   string
	SourceURLOrigin      urlpolicy.Origin
	PromisorAccept       transport.PromisorAcceptOptions
}

// FinalCloneConfigRequest specifies the remote, promisor, bundle-URI, branch
// tracking, sparse-checkout, and submodule-recursion configuration entries
// written at clone completion.
type FinalCloneConfigRequest struct {
	EnableSparseCone    bool
	RemoteName          string
	RemoteURL           string
	FetchSpecs          []refspec.Spec
	Mirror              bool
	TagMode             opt.Val[TagFollowMode]
	Promisor            bool
	PartialFilter       string
	PromisorEdits       []transport.ProposedPromisorEdit
	BundleURI           string
	BundleCreationToken opt.Val[uint64]
	Branch              reference.Name
	BranchRemote        string
	BranchMerge         reference.Name
	SubmoduleActive     []string
	SubmoduleRecurse    bool
	WaitBound           time.Duration
}
