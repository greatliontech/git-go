package main

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"time"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
)

type gitDaemonServer struct {
	ln     net.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (s *gitDaemonServer) Addr() string {
	return s.ln.Addr().String()
}

func (s *gitDaemonServer) Close() {
	s.cancel()
	_ = s.ln.Close()
	s.wg.Wait()
}

// startGitDaemon serves read-only git:// TCP clones with a shared connection
// limiter and per-connection repository opener.
func startGitDaemon(ctx context.Context, backend *forgeBackend) (*gitDaemonServer, error) {
	daemonCtx, cancel := context.WithCancel(ctx)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		return nil, err
	}

	// Share one limiter across all accepted TCP sockets to cap concurrent daemon sessions.
	limiter := transport.NewDaemonConnectionLimiter(8)
	s := &gitDaemonServer{ln: ln, cancel: cancel}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			rawConn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(c net.Conn) {
				defer connWg.Done()
				defer func() { _ = c.Close() }()

				var peerIP string
				if tcpAddr, ok := c.RemoteAddr().(*net.TCPAddr); ok {
					peerIP = tcpAddr.IP.String()
				}
				dOpts := transport.DefaultDaemonOptions()
				dOpts.BasePath = backend.reposRoot
				dOpts.ExportAll = true
				dOpts.Limiter = limiter
				dOpts.InitTimeout = 5 * time.Second
				dOpts.Timeout = 15 * time.Second
				dOpts.PeerAddress = c.RemoteAddr().String()
				dOpts.PeerIP = peerIP
				// Opener maps daemon candidate paths to read-only UploadPack handlers and
				// releases the repo handle when the TCP transfer closes.
				dOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(
					oCtx context.Context,
					candidatePath string,
				) (*transport.DaemonRepository, bool, error) {
					backend.mu.Lock()
					repo, oErr := gitdir.Open(oCtx, candidatePath, gitdir.DefaultOpenOptions())
					if oErr != nil {
						backend.mu.Unlock()
						return nil, false, nil
					}
					upOpts := transport.DefaultUploadPackOptions()
					upOpts.Objects = repo.Objects()
					upOpts.References = repo.References()
					return &transport.DaemonRepository{
						ResolvedPath: candidatePath,
						ExportOK:     true,
						Handler:      transport.NewUploadPackHandler(upOpts),
						Close: func() error {
							err := gitdir.Close(repo)
							backend.mu.Unlock()
							return err
						},
					}, true, nil
				})
				_, _ = transport.ServeGitTCP(daemonCtx, c, c, dOpts, nil)
			}(rawConn)
		}
	}()
	return s, nil
}

// exerciseGitDaemon clones the repository over git:// and verifies refs/heads/main
// reflects commits previously pushed over HTTP and SSH.
func exerciseGitDaemon(
	ctx context.Context,
	tmpRoot string,
	daemonAddr string,
	expectedTip object.ID,
) (object.ID, error) {
	gitTCPURL := fmt.Sprintf("git://%s/acme/engine.git", daemonAddr)
	dial := transport.DefaultDialOptions()
	dial.UserInitiated = true
	dial.Carriers = transport.NewCarrierSet(
		transport.CarrierEntry{Name: "git", Carrier: transport.NewGitTCPCarrier(transport.DefaultGitTCPOptions())},
	)

	cloneDir := filepath.Join(tmpRoot, "daemon-client")
	cloneOpts := git.DefaultCloneOptions()
	cloneOpts.Bare = true
	cloneOpts.Dial = dial
	cloneRes, err := git.Clone(ctx, gitTCPURL, cloneDir, cloneOpts)
	if err != nil {
		return object.ID{}, fmt.Errorf("git:// daemon clone: %w", err)
	}
	defer func() { _ = cloneRes.Repository.Close() }()

	mainRefVal, err := cloneRes.Repository.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil {
		return object.ID{}, fmt.Errorf("lookup refs/heads/main in daemon clone: %w", err)
	}
	if mainRefVal.TargetID() != expectedTip {
		return object.ID{}, fmt.Errorf("daemon clone tip = %s, want %s", mainRefVal.TargetID(), expectedTip)
	}
	return mainRefVal.TargetID(), nil
}
