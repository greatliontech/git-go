package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
)

// HostedRepo holds the in-memory object and reference stores served over mempipe://.
type HostedRepo struct {
	Objects object.Store
	Refs    reference.Store
}

// MempipeFabric routes mempipe://<repo> stream conversations in-memory to
// transport.ServeUploadPack and transport.ServeReceivePack.
type MempipeFabric struct {
	mu          sync.RWMutex
	repos       map[string]*HostedRepo
	uploadCalls atomic.Int64
	pushCalls   atomic.Int64
}

func newMempipeFabric() *MempipeFabric {
	return &MempipeFabric{
		repos: make(map[string]*HostedRepo),
	}
}

func (f *MempipeFabric) CreateRepo(name string, format object.Format) (*HostedRepo, error) {
	objs, err := objmem.New(format, objmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	refs, err := refmem.New(format, refmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	r := &HostedRepo{Objects: objs, Refs: refs}
	f.mu.Lock()
	f.repos[name] = r
	f.mu.Unlock()
	return r, nil
}

func (f *MempipeFabric) lookupRepo(name string) (*HostedRepo, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	r, ok := f.repos[name]
	return r, ok
}

type pipeOnceCloser struct {
	once sync.Once
	fn   func() error
	err  error
}

func (c *pipeOnceCloser) Close() error {
	c.once.Do(func() {
		c.err = c.fn()
	})
	return c.err
}

// Carrier returns a transport.Carrier handling the custom "mempipe" scheme via
// Address.ParseURL and transport.NewStreamConversationWithHalfClose.
func (f *MempipeFabric) Carrier() transport.Carrier {
	return transport.CarrierFunc(func(ctx context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		u, err := req.Address.ParseURL()
		if err != nil {
			return nil, err
		}
		repoKey := strings.Trim(u.Host+u.Path, "/")
		repo, ok := f.lookupRepo(repoKey)
		if !ok {
			return nil, transport.NewCarrierFailureError(
				"mempipe",
				transport.ConversationStream,
				"open",
				req.Address.Redacted(),
				fmt.Sprintf("unknown mempipe repository %q", repoKey),
				nil,
			)
		}

		effVer, err := transport.EffectiveClientVersion(req.OfferedVersion, req.Service)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// Decouple persistent stream serving from the initial caller's per-operation
		// context so subsequent calls on a reused Protocol v2 Peer remain alive until
		// Conversation.Close() tears down the stream.
		srvCtx, cancelSrv := context.WithCancel(context.WithoutCancel(ctx))

		c2sR, c2sW := io.Pipe()
		s2cR, s2cW := io.Pipe()
		srvCloser := &pipeOnceCloser{
			fn: func() error {
				_ = s2cW.Close()
				return c2sR.Close()
			},
		}

		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			defer func() { _ = srvCloser.Close() }()

			ex := transport.ServerExchange{
				Kind:            transport.ConversationStream,
				Version:         opt.Of(effVer),
				ExtraParameters: req.ExtraParameters,
				RepositoryPath:  repoKey,
				Reader:          c2sR,
				Writer:          s2cW,
				Closer:          srvCloser,
			}

			switch req.Service {
			case transport.ServiceUploadPack:
				f.uploadCalls.Add(1)
				upOpts := transport.DefaultUploadPackOptions()
				upOpts.Format = repo.Objects.Format()
				upOpts.Objects = repo.Objects
				upOpts.References = repo.Refs
				if effVer == transport.ProtocolV2 {
					// Protocol v2 streams advertise capabilities once, then handle
					// multiple client commands until EOF on the same pipe.
					advEx := ex
					advEx.AdvertiseOnly = true
					advEx.Closer = nil
					if _, err := transport.ServeUploadPack(srvCtx, advEx, upOpts); err != nil {
						return
					}
					for {
						rec, err := transport.ServeUploadPack(srvCtx, ex, upOpts)
						if err != nil || rec.Phase == "eof" {
							return
						}
					}
				}
				_, _ = transport.ServeUploadPack(srvCtx, ex, upOpts)
			case transport.ServiceReceivePack:
				f.pushCalls.Add(1)
				rpOpts := transport.DefaultReceivePackOptions()
				rpOpts.Format = repo.Objects.Format()
				rpOpts.Objects = repo.Objects
				rpOpts.Persister = repo.Objects
				rpOpts.References = repo.Refs
				rpOpts.Updater = repo.Refs
				rpOpts.UnpackLimit = 1000
				_, _ = transport.ServeReceivePack(srvCtx, ex, rpOpts)
			default:
				_ = s2cW.CloseWithError(fmt.Errorf("unsupported service %s", req.Service))
			}
		}()

		meta := transport.CarrierMetadata{
			Carrier:     "mempipe",
			Destination: req.Address.Redacted(),
			Kind:        transport.ConversationStream,
			Service:     req.Service,
		}
		var closeOnce sync.Once
		closeAll := func() error {
			closeOnce.Do(func() {
				cancelSrv()
				_ = c2sW.Close()
				_ = s2cR.Close()
				<-srvDone
			})
			return nil
		}
		// Wire c2sW.Close as the half-close hook so clients can finish sending
		// commands/packs while continuing to read the server's response stream.
		return transport.NewStreamConversationWithHalfClose(
			meta,
			s2cR,
			c2sW,
			c2sW.Close,
			closeAll,
		)
	})
}

// DialOptions registers the custom "mempipe" carrier and wraps the default
// scheme policy with AllowRegisteredCarriers so non-user-initiated dials (such
// as submodules or redirects) also admit the registered scheme while still
// rejecting unknown schemes.
func (f *MempipeFabric) DialOptions() transport.DialOptions {
	carriers := transport.NewCarrierSet(
		transport.CarrierEntry{Name: "mempipe", Carrier: f.Carrier()},
	)
	dial := transport.DefaultDialOptions()
	dial.Carriers = carriers
	dial.SchemePolicy = transport.AllowRegisteredCarriers(
		carriers,
		transport.DefaultGitSchemePolicy(),
	)
	return dial
}
