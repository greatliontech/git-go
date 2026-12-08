package gitdir

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// LocalCarrierOptions configures [NewLocalCarrier] using plain scalar fields
// paired with [DefaultLocalCarrierOptions].
type LocalCarrierOptions struct {
	Open                OpenOptions
	StartingDir         string
	SparsePatternParser pattern.PathPatternParser
}

// DefaultLocalCarrierOptions returns standard [LocalCarrierOptions] using
// [DefaultOpenOptions].
func DefaultLocalCarrierOptions() LocalCarrierOptions {
	return LocalCarrierOptions{
		Open: DefaultOpenOptions(),
	}
}

// NewLocalCarrier returns an in-process [transport.Carrier] for local-path and
// `file://` repository addresses backed directly by [Open] without spawning
// external subprocesses or executing any hooks from the target repository.
func NewLocalCarrier(opts LocalCarrierOptions) transport.Carrier {
	return transport.CarrierFunc(func(ctx context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		if ctx == nil {
			panic("gitdir: nil context.Context in LocalCarrier.Open is misuse")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		addr := req.Address
		if addr.Kind() != transport.AddressLocal &&
			!(addr.Kind() == transport.AddressFile && (addr.Host() == "" || strings.EqualFold(addr.Host(), "localhost"))) {
			return nil, transport.NewCarrierFailureError("file", transport.ConversationUnknown, "open", addr.Raw(), "address is not a local path or localhost file:// URL", nil)
		}
		if req.Origin.Kind != "" || req.URLPolicy != nil {
			if err := urlpolicy.Check(ctx, req.URLPolicy, urlpolicy.URLCheckRequest{
				Target: addr.Raw(),
				Origin: req.Origin,
			}); err != nil {
				return nil, err
			}
		}

		openOpts := opts.Open
		if openOpts.URLPolicy == nil {
			openOpts.URLPolicy = req.URLPolicy
		}
		if opts.StartingDir != "" && openOpts.Resolve.StartingDir == "" {
			openOpts.Resolve.StartingDir = opts.StartingDir
		}

		openPath := addr.Path()
		if addr.Kind() == transport.AddressLocal && opts.StartingDir != "" {
			openPath = ResolveRelativeHostPath(opts.StartingDir, openPath)
		}

		repo, err := openLocalCarrierCandidate(ctx, openPath, openOpts)
		if err != nil {
			return nil, err
		}

		objs := repo.Objects()
		refs := repo.References()
		noopEvents := transport.EventSinkFunc(func(transport.Event) {})

		upOpts := transport.DefaultUploadPackOptions()
		upOpts.Format = repo.Format()
		upOpts.Objects = objs
		upOpts.References = refs
		if sh, ok := object.UnwrapAs[shallow.Source](objs); ok {
			upOpts.Shallow = sh
		}
		if pr, ok := object.UnwrapAs[promisor.Source](objs); ok {
			upOpts.Promisor = pr
		}
		upOpts.IDPolicy = transport.IDPolicyAnythingInStore
		upOpts.SparsePatternParser = opts.SparsePatternParser
		upOpts.Events = noopEvents

		rpOpts := transport.DefaultReceivePackOptions()
		rpOpts.Format = repo.Format()
		rpOpts.Objects = objs
		rpOpts.Persister = objs
		rpOpts.References = refs
		rpOpts.AllReferences = repo.RawReferences()
		rpOpts.Updater = refs
		rpOpts.IDPolicy = transport.IDPolicyAnythingInStore
		rpOpts.Events = noopEvents

		memOpts := transport.DefaultInMemoryDialerOptions()
		memOpts.Format = repo.Format()
		memOpts.UploadPack = upOpts
		memOpts.ReceivePack = rpOpts

		conv, err := transport.NewInMemoryCarrier(memOpts).Open(ctx, req)
		if err != nil {
			_ = Close(repo)
			return nil, err
		}
		return &closingLocalRepoConversation{
			Conversation: conv,
			repo:         repo,
		}, nil
	})
}

func openLocalCarrierCandidate(ctx context.Context, rawPath string, openOpts OpenOptions) (*repository.Repository, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := validateOpenOptions(rawPath, openOpts); err != nil {
		return nil, err
	}
	layout, ok, err := resolveLocalRemoteLayout(ctx, rawPath, openOpts.Resolve, openOpts.Trust)
	if !ok {
		return nil, err
	}
	return openResolvedLayout(ctx, layout, openOpts)
}

type closingLocalRepoConversation struct {
	transport.Conversation
	repo     *repository.Repository
	once     sync.Once
	closeErr error
}

func (c *closingLocalRepoConversation) CloseWrite() error {
	if hc, ok := c.Conversation.(transport.HalfCloser); ok {
		return hc.CloseWrite()
	}
	return nil
}

func (c *closingLocalRepoConversation) Close() error {
	c.once.Do(func() {
		convErr := c.Conversation.Close()
		repoErr := Close(c.repo)
		c.closeErr = errors.Join(convErr, repoErr)
	})
	return c.closeErr
}
