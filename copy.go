package git

import (
	"context"
	"slices"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
)

// CopyOptions configures symmetric [Copy] replication using plain scalar fields
// paired with [DefaultCopyOptions].
type CopyOptions struct {
	Specs          []refspec.Spec
	SourceFormat   object.Format
	CopyHEAD       opt.Toggle
	Force          bool
	Prune          bool
	Atomic         bool
	DryRun         bool
	Dial           transport.DialOptions
	FetchTransfer  remote.FetchTransferOptions
	PushTransfer   remote.PushTransferOptions
	StagingObjects remote.ObjectDestination
	MappingTable   translate.MappingTable
	Validator      reference.Validator
	GlobCompiler   pattern.GlobCompiler
	Committer      object.Identity
	HistoryMessage string
	Events         transport.EventSink
}

// DefaultCopyOptions returns standard hermetic [CopyOptions] using pure-Go
// transport carriers (including in-process local repository dialing).
func DefaultCopyOptions() CopyOptions {
	def := remote.DefaultCopyOptions()
	return CopyOptions{
		CopyHEAD:      def.CopyHEAD,
		Dial:          defaultPureGoDialOptions(),
		FetchTransfer: def.FetchTransfer,
		PushTransfer:  def.PushTransfer,
	}
}

// CopyResult summarizes a completed [Copy] replication across store or
// transport endpoints.
type CopyResult struct {
	remote.CopyResult
}

// Copy symmetrically replicates references and reachable objects between any
// combination of local object/reference stores and remote transport peers
// (`Store -> Store`, `Peer -> Store`, `Store -> Peer`, `Peer -> Peer`),
// including `SHA-1 <-> SHA-256` cross-format object translation across any
// endpoint combination.
func Copy(ctx context.Context, src remote.CopySource, dst remote.CopyDestination, opts CopyOptions) (CopyResult, error) {
	if ctx == nil {
		panic("git: nil context.Context in Copy is misuse")
	}
	res, err := remote.Copy(ctx, src, dst, remote.CopyOptions{
		Specs:          slices.Clone(opts.Specs),
		SourceFormat:   opts.SourceFormat,
		CopyHEAD:       opts.CopyHEAD,
		Force:          opts.Force,
		Prune:          opts.Prune,
		Atomic:         opts.Atomic,
		DryRun:         opts.DryRun,
		Dial:           opts.Dial,
		FetchTransfer:  opts.FetchTransfer,
		PushTransfer:   opts.PushTransfer,
		StagingObjects: opts.StagingObjects,
		MappingTable:   opts.MappingTable,
		Validator:      opts.Validator,
		GlobCompiler:   opts.GlobCompiler,
		Committer:      opts.Committer,
		HistoryMessage: opts.HistoryMessage,
		Events:         opts.Events,
	})
	return CopyResult{CopyResult: res}, err
}
